package main

import (
	"context"
	"errors"
	"strconv"

	"github.com/getsentry/sentry-go"
)

// Track-scoped context is passed only through the background job. Never attach
// media names, catalog paths, audio contents, or detector credentials.
type genreReportContextKey struct{}

type genreReportContext struct {
	key   trackGenreAnalysisKey
	bytes int64
}

func withGenreReportContext(ctx context.Context, key trackGenreAnalysisKey, size int64) context.Context {
	return context.WithValue(ctx, genreReportContextKey{}, genreReportContext{key: key, bytes: size})
}

// Wrap errors without changing their retry/terminal classification. Outer
// wrappers add segment/attempt information; the innermost stage identifies the
// operation that actually failed.
type genreStageError struct {
	operation      string
	segment        int
	attempt        int
	segmentBytes   int64
	segmentSeconds float64
	err            error
}

func (e *genreStageError) Error() string { return e.operation + ": " + e.err.Error() }
func (e *genreStageError) Unwrap() error { return e.err }

func genreStage(operation string, err error) error {
	if err == nil {
		return nil
	}
	return &genreStageError{operation: operation, err: err}
}

func genreSegmentStage(operation string, segment, attempt int, err error) error {
	if err == nil {
		return nil
	}
	return &genreStageError{operation: operation, segment: segment, attempt: attempt, err: err}
}

// Report actual failures at their boundary, including terminal track failures
// and detector availability errors. Normal cancellation is not a failure.
func captureGenreError(ctx context.Context, err error, operation string, tags map[string]string) {
	if err == nil || isCancellationOnly(err) {
		return
	}
	if tags == nil {
		tags = make(map[string]string)
	}
	tags["component"] = "genre_analysis"
	tags["operation"] = operation
	if info, ok := ctx.Value(genreReportContextKey{}).(genreReportContext); ok {
		tags["track_id"] = strconv.FormatInt(info.key.ID, 10)
		tags["audio_revision"] = strconv.FormatInt(info.key.audioRevision, 10)
		tags["analysis_revision"] = redactSentryText(info.key.revision)
		tags["model_version"] = redactSentryText(info.key.modelVersion)
		if info.bytes >= 0 {
			tags["input_bytes"] = strconv.FormatInt(info.bytes, 10)
		}
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if stage, ok := cause.(*genreStageError); ok {
			tags["operation"] = stage.operation
			if stage.segment > 0 {
				tags["segment"] = strconv.Itoa(stage.segment)
			}
			if stage.attempt > 0 {
				tags["attempt"] = strconv.Itoa(stage.attempt)
			}
			if stage.segmentBytes > 0 {
				tags["segment_bytes"] = strconv.FormatInt(stage.segmentBytes, 10)
			}
			if stage.segmentSeconds > 0 {
				tags["segment_seconds"] = strconv.FormatFloat(stage.segmentSeconds, 'f', 3, 64)
			}
		}
	}
	var detector *genreDetectorError
	if errors.As(err, &detector) {
		tags["detector_http_status"] = strconv.Itoa(detector.status)
		if detector.retryAfter > 0 {
			tags["detector_retry_after"] = detector.retryAfter.String()
		}
	}
	var media *genreMediaCommandError
	if errors.As(err, &media) {
		tags["media_error"] = media.category
		tags["media_exit_code"] = strconv.Itoa(media.exitCode)
		if media.codec != "" {
			tags["media_codec"] = media.codec
		}
	}
	// Background work shares the global Sentry client, not its mutable scope.
	// Keep track metadata and grouping isolated from other concurrent jobs.
	hub := sentry.GetHubFromContext(ctx)
	if hub == nil && sentryCaptureStateFromContext(ctx) == nil {
		hub = sentry.CurrentHub()
	}
	if hub == nil || hub.Client() == nil {
		return
	}
	hub = hub.Clone()
	fingerprint := []string{"{{ default }}", "genre_analysis", tags["operation"]}
	if category := tags["media_error"]; category != "" {
		fingerprint = append(fingerprint, category)
	}
	if status := tags["detector_http_status"]; status != "" {
		fingerprint = append(fingerprint, status)
	}
	hub.Scope().SetFingerprint(fingerprint)
	captureSentryErrorWithTags(sentry.SetHubOnContext(ctx, hub), err, tags)
}

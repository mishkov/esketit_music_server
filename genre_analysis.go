package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	genreScanBatchSize = 100
	genreScanBudget    = 5 * time.Minute
	genreTrackRetry    = time.Hour
)

type genreAnalysis struct {
	store    *trackStore
	detector genreDetector
	interval time.Duration
	revision string
	limits   genreAudioLimits
	media    genreAudioProcessor
}

func (a *genreAnalysis) run(ctx context.Context) {
	defer a.detector.client.CloseIdleConnections()
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()

	var nextScan time.Time
	var backoff time.Duration
	var incident string
	for ctx.Err() == nil {
		if !time.Now().Before(nextScan) {
			err := a.scan(ctx)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				if incident != "" {
					log.Print("genre analysis resumed")
				}
				incident, backoff = "", 0
			} else {
				backoff = min(backoff*2, 15*time.Minute)
				if backoff < 30*time.Second {
					backoff = 30 * time.Second
				}
				var upstream *genreDetectorError
				upstreamFailure := errors.As(err, &upstream)
				delay := backoff
				if upstreamFailure && upstream.retryAfter > delay {
					delay = upstream.retryAfter
				}
				nextScan = time.Now().Add(delay)
				message := safeOperationalError(err)
				if message != incident {
					log.Printf("genre analysis paused for at least %s: %s", delay, message)
					incident = message
				}
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *genreAnalysis) scan(ctx context.Context) (runErr error) {
	reportCtx := ctx
	defer func() {
		if recover() != nil {
			runErr = errors.New("genre analysis panicked during a scan")
			captureGenreError(reportCtx, runErr, "genre.scan.panic", nil)
		}
	}()

	model, err := a.detector.readyModel(ctx)
	if err != nil {
		if ctx.Err() == nil {
			captureGenreError(ctx, err, "genre.detector.health", map[string]string{"analysis_revision": redactSentryText(a.revision)})
		}
		return err
	}
	started := time.Now()
	repo := newDomainRepositories(a.store.db).genres
	items, err := repo.tracksDueForGenreAnalysis(ctx, model, a.revision, started, genreScanBatchSize)
	if err != nil {
		err = fmt.Errorf("select pending genre analyses: %w", err)
		if ctx.Err() == nil {
			captureGenreError(ctx, err, "genre.scan.select", map[string]string{"analysis_revision": redactSentryText(a.revision), "model_version": redactSentryText(model)})
		}
		return err
	}
	for _, item := range items {
		if ctx.Err() != nil || time.Since(started) >= genreScanBudget {
			break
		}
		reportCtx = withGenreReportContext(ctx, trackGenreAnalysisKey{genreAudioTarget: item, modelVersion: model, revision: a.revision}, -1)
		if err := a.analyzeTrack(reportCtx, item, model); err != nil {
			return err
		}
	}
	return nil
}

// analyzeTrack is also the execution path for a future operator-requested
// rerun. The caller chooses the track; only the scheduler filters due tracks.
func (a *genreAnalysis) analyzeTrack(ctx context.Context, item genreAudioTarget, model string) (runErr error) {
	key := trackGenreAnalysisKey{genreAudioTarget: item, modelVersion: model, revision: a.revision}
	ctx = withGenreReportContext(ctx, key, -1)
	defer func() {
		if runErr != nil && ctx.Err() == nil {
			captureGenreError(ctx, runErr, "genre.track", nil)
		}
	}()
	file, info, err := openGenreAudio(a.store.songsDir, item.AudioFilePath)
	if errors.Is(err, errGenreAudioUnsupported) {
		return a.recordFailure(ctx, key, genreStage("genre.audio.open", err), "unsupported_audio", false)
	}
	if err != nil {
		return a.recordFailure(ctx, key, genreStage("genre.audio.open", err), "local_audio_unavailable", true)
	}
	ctx = withGenreReportContext(ctx, key, info.Size())
	defer func() {
		if err := file.Close(); err != nil {
			captureGenreError(ctx, err, "genre.audio.close", nil)
		}
	}()

	if info.Size() == 0 {
		return a.recordFailure(ctx, key, genreStage("genre.audio.inspect", errors.New("empty audio file")), "empty_audio", false)
	}
	result, err := a.detectTrackAudio(ctx, file, info.Size(), model)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case errors.Is(err, errGenreInvalidMedia):
			return a.recordFailure(ctx, key, err, errGenreInvalidMedia.Error(), false)
		case errors.Is(err, errGenreMediaLimits):
			return a.recordFailure(ctx, key, err, errGenreMediaLimits.Error(), false)
		case errors.Is(err, errGenreMediaTimeout):
			return a.recordFailure(ctx, key, err, errGenreMediaTimeout.Error(), true)
		}
		var failure *genreDetectorError
		if errors.As(err, &failure) {
			switch failure.status {
			case http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
				return a.recordFailure(ctx, key, err, failure.reason, false)
			case http.StatusRequestTimeout, http.StatusGatewayTimeout:
				return a.recordFailure(ctx, key, err, failure.reason, true)
			}
		}
		return err
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}
	current, err := os.Lstat(file.Name())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return genreStage("genre.audio.recheck", err)
	}
	if !current.Mode().IsRegular() || !os.SameFile(info, current) ||
		current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return nil
	}

	labels, scores, err := encodeGenreScores(result)
	if err != nil {
		return genreStage("genre.scores.encode", err)
	}
	if err := a.store.unitOfWork.WithinTransaction(ctx, func(repositories domainRepositories) error {
		return repositories.genres.saveTrackGenreAnalysis(ctx, key, labels, scores, time.Now())
	}); err != nil {
		return genreStage("genre.persistence.save", err)
	}
	return nil
}

// A track has exactly one persisted vector, whether it was sent unchanged or
// analyzed through five independently prepared, sequential detector requests.
func (a *genreAnalysis) detectTrackAudio(ctx context.Context, file *os.File, size int64, model string) (detectorGenreResult, error) {
	probeContext, cancel := context.WithTimeout(ctx, genreMediaTimeout)
	info, err := a.media.probe(probeContext, file)
	cancel()
	if err != nil {
		return detectorGenreResult{}, genreStage("genre.audio.probe", genreMediaContextError(ctx, err))
	}
	if !validGenreDuration(info.duration) {
		return detectorGenreResult{}, genreStage("genre.audio.probe", errGenreInvalidMedia)
	}
	if size <= a.limits.maxBytes && info.duration <= a.limits.maxSeconds {
		result, err := a.detector.detect(ctx, io.NewSectionReader(file, 0, size), size, model)
		if err != nil {
			return detectorGenreResult{}, genreStage("genre.detector.full_track", err)
		}
		return result, nil
	}

	directory, err := os.MkdirTemp("", "esketit-genre-*")
	if err != nil {
		return detectorGenreResult{}, genreStage("genre.audio.temp_create", err)
	}
	defer func() {
		if err := os.RemoveAll(directory); err != nil {
			captureGenreError(ctx, err, "genre.audio.cleanup", nil)
		}
	}()
	output := filepath.Join(directory, "segment")
	var aggregate genreScoreAggregate
	for index := 0; index < genreSegmentCount; index++ {
		segment, size, duration, err := a.prepareGenreSegment(ctx, file, info, output, index)
		if err != nil {
			return detectorGenreResult{}, genreSegmentStage("genre.audio.prepare", index+1, 0, err)
		}
		result, err := func() (detectorGenreResult, error) {
			defer closeGenreSegment(ctx, segment, index+1)
			return a.detector.detect(ctx, io.NewSectionReader(segment, 0, size), size, model)
		}()
		if err != nil {
			return detectorGenreResult{}, &genreStageError{operation: "genre.detector.segment", segment: index + 1, segmentBytes: size, segmentSeconds: duration, err: err}
		}
		if ctx.Err() != nil {
			return detectorGenreResult{}, ctx.Err()
		}
		if err := aggregate.add(result, duration); err != nil {
			return detectorGenreResult{}, genreSegmentStage("genre.scores.aggregate", index+1, 0, err)
		}
	}
	result, err := aggregate.result()
	return result, genreStage("genre.scores.aggregate", err)
}

func (a *genreAnalysis) recordFailure(ctx context.Context, key trackGenreAnalysisKey, cause error, reason string, retry bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	outcome := "terminal_failure"
	if retry {
		outcome = "retry_scheduled"
	}
	captureGenreError(ctx, cause, "genre.track.failure", map[string]string{"outcome": outcome, "failure_reason": reason})
	var nextAttempt *time.Time
	if retry {
		when := time.Now().Add(genreTrackRetry)
		nextAttempt = &when
	}
	err := newDomainRepositories(a.store.db).genres.saveTrackGenreFailure(ctx, key, reason, nextAttempt)
	if err != nil {
		return genreStage("genre.persistence.failure", err)
	}
	log.Printf("genre analysis skipped track %d: %s", key.ID, reason)
	return nil
}

var errGenreAudioUnsupported = errors.New("genre analysis requires a locally stored song")

func genreAudioFileName(audioPath string) (string, bool) {
	encoded, local := strings.CutPrefix(audioPath, "/api/songs/")
	if !local {
		return "", false
	}
	name, err := url.PathUnescape(encoded)
	if err != nil {
		return "", false
	}
	clean, err := sanitizeSongFileName(name)
	return clean, err == nil && clean == name
}

func openGenreAudio(directory, audioPath string) (*os.File, os.FileInfo, error) {
	name, ok := genreAudioFileName(audioPath)
	if !ok {
		return nil, nil, errGenreAudioUnsupported
	}

	songsMutationMu.RLock()
	defer songsMutationMu.RUnlock()
	path := filepath.Join(directory, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("inspect genre analysis audio: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errGenreAudioUnsupported
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open genre analysis audio: %w", err)
	}
	opened, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, fmt.Errorf("stat genre analysis audio: %w", err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		file.Close()
		return nil, nil, errGenreAudioUnsupported
	}
	return file, opened, nil
}

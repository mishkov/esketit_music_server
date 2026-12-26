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
					if !upstreamFailure || (upstream.status != 0 && upstream.status != http.StatusServiceUnavailable && upstream.status != http.StatusTooManyRequests) {
						captureSentryError(ctx, err, "genre_analysis", "genre.scan")
					}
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
	defer func() {
		if recover() != nil {
			runErr = errors.New("genre analysis panicked during a scan")
		}
	}()

	model, err := a.detector.readyModel(ctx)
	if err != nil {
		return err
	}
	started := time.Now()
	repo := newDomainRepositories(a.store.db).genres
	items, err := repo.tracksDueForGenreAnalysis(ctx, model, a.revision, started, genreScanBatchSize)
	if err != nil {
		return fmt.Errorf("select pending genre analyses: %w", err)
	}
	for _, item := range items {
		if ctx.Err() != nil || time.Since(started) >= genreScanBudget {
			break
		}
		if err := a.analyzeTrack(ctx, item, model); err != nil {
			return err
		}
	}
	return nil
}

// analyzeTrack is also the execution path for a future operator-requested
// rerun. The caller chooses the track; only the scheduler filters due tracks.
func (a *genreAnalysis) analyzeTrack(ctx context.Context, item genreAudioTarget, model string) error {
	key := trackGenreAnalysisKey{genreAudioTarget: item, modelVersion: model, revision: a.revision}
	file, info, err := openGenreAudio(a.store.songsDir, item.AudioFilePath)
	if errors.Is(err, errGenreAudioUnsupported) {
		return a.recordFailure(ctx, key, "unsupported_audio", false)
	}
	if err != nil {
		captureSentryError(ctx, err, "genre_analysis", "genre.audio.open")
		return a.recordFailure(ctx, key, "local_audio_unavailable", true)
	}
	defer file.Close()

	if info.Size() == 0 {
		return a.recordFailure(ctx, key, "empty_audio", false)
	}
	result, err := a.detector.detect(ctx, io.NewSectionReader(file, 0, info.Size()), info.Size(), model)
	if err != nil {
		var failure *genreDetectorError
		if errors.As(err, &failure) {
			switch failure.status {
			case http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
				return a.recordFailure(ctx, key, failure.reason, false)
			case http.StatusRequestTimeout, http.StatusGatewayTimeout:
				return a.recordFailure(ctx, key, failure.reason, true)
			}
		}
		return err
	}

	current, err := os.Lstat(file.Name())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("recheck genre analysis audio: %w", err)
	}
	if !current.Mode().IsRegular() || !os.SameFile(info, current) ||
		current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return nil
	}

	labels, scores, err := encodeGenreScores(result)
	if err != nil {
		return err
	}
	if err := a.store.unitOfWork.WithinTransaction(ctx, func(repositories domainRepositories) error {
		return repositories.genres.saveTrackGenreAnalysis(ctx, key, labels, scores, time.Now())
	}); err != nil {
		return fmt.Errorf("save genre analysis: %w", err)
	}
	return nil
}

func (a *genreAnalysis) recordFailure(ctx context.Context, key trackGenreAnalysisKey, reason string, retry bool) error {
	var nextAttempt *time.Time
	if retry {
		when := time.Now().Add(genreTrackRetry)
		nextAttempt = &when
	}
	err := newDomainRepositories(a.store.db).genres.saveTrackGenreFailure(ctx, key, reason, nextAttempt)
	if err != nil {
		return fmt.Errorf("save genre analysis failure: %w", err)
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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultGenreScanInterval = time.Hour
	defaultGenreRevision     = "v1"
	genreLabelCount          = 400
	maxGenreResponseBytes    = 256 << 10
)

type genreDetector struct {
	origin *url.URL
	token  string
	client *http.Client
}

type genreDetectorError struct {
	status     int
	reason     string
	retryAfter time.Duration
}

func (e *genreDetectorError) Error() string {
	if e.status == 0 {
		return e.reason
	}
	return fmt.Sprintf("%s (HTTP %d)", e.reason, e.status)
}

type detectorGenre struct {
	Label string   `json:"label"`
	Score *float64 `json:"score"`
}

type detectorGenreResult struct {
	ModelVersion string          `json:"model_version"`
	Genres       []detectorGenre `json:"genres"`
}

func loadGenreAnalysis(store *trackStore) (*genreAnalysis, error) {
	origin := strings.TrimSpace(os.Getenv("GENRE_SERVICE_URL"))
	if origin == "" {
		return nil, nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("GENRE_SERVICE_URL must be an HTTP(S) origin")
	}
	token := strings.TrimSpace(os.Getenv("GENRE_SERVICE_TOKEN"))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("GENRE_SERVICE_TOKEN must contain a bearer token")
	}
	interval := defaultGenreScanInterval
	if raw := strings.TrimSpace(os.Getenv("GENRE_SCAN_INTERVAL")); raw != "" {
		interval, err = time.ParseDuration(raw)
		if err != nil || interval < time.Second {
			return nil, errors.New("GENRE_SCAN_INTERVAL must be a duration of at least one second")
		}
	}
	revision := strings.TrimSpace(os.Getenv("GENRE_ANALYSIS_REVISION"))
	if revision == "" {
		revision = defaultGenreRevision
	}
	if len(revision) > 128 {
		return nil, errors.New("GENRE_ANALYSIS_REVISION must contain at most 128 bytes")
	}
	limits := genreAudioLimits{maxBytes: 32 << 20, maxSeconds: 600}
	for _, setting := range []struct {
		name             string
		minimum, maximum int64
		apply            func(int64)
	}{
		{"GENRE_MAX_INPUT_BYTES", 1, 256 << 20, func(value int64) { limits.maxBytes = value }},
		{"GENRE_MAX_AUDIO_SECONDS", 3, 3600, func(value int64) { limits.maxSeconds = float64(value) }},
	} {
		if raw := strings.TrimSpace(os.Getenv(setting.name)); raw != "" {
			value, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || value < setting.minimum || value > setting.maximum {
				return nil, fmt.Errorf("%s must be an integer from %d to %d", setting.name, setting.minimum, setting.maximum)
			}
			setting.apply(value)
		}
	}
	ffprobe := strings.TrimSpace(os.Getenv("FFPROBE_BINARY"))
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &genreAnalysis{
		store: store, interval: interval, revision: revision, limits: limits,
		media: ffmpegGenreAudio{ffmpeg: audioFFmpegBinary(), ffprobe: ffprobe},
		detector: genreDetector{origin: u, token: token, client: &http.Client{
			Transport: transport, Timeout: 135 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}},
	}, nil
}

func (d genreDetector) readyModel(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var result struct {
		Status       string `json:"status"`
		ModelVersion string `json:"model_version"`
	}
	if err := d.request(ctx, http.MethodGet, "/healthz", nil, 0, &result); err != nil {
		return "", err
	}
	if result.Status != "ready" || !validGenreModelVersion(result.ModelVersion) {
		return "", errors.New("invalid genre detector health response")
	}
	return result.ModelVersion, nil
}

func (d genreDetector) detect(ctx context.Context, audio io.Reader, size int64, model string) (detectorGenreResult, error) {
	var result detectorGenreResult
	if err := d.request(ctx, http.MethodPost, "/v1/detect-genre", audio, size, &result); err != nil {
		return detectorGenreResult{}, err
	}
	if result.ModelVersion != model || len(result.Genres) != genreLabelCount {
		return detectorGenreResult{}, errors.New("genre detector returned an unexpected model version or label count")
	}
	for _, genre := range result.Genres {
		if genre.Label == "" || len(genre.Label) > 256 || strings.TrimSpace(genre.Label) != genre.Label ||
			genre.Score == nil || *genre.Score < 0 || *genre.Score > 1 {
			return detectorGenreResult{}, errors.New("genre detector returned an invalid label or score")
		}
	}
	return result, nil
}

func validGenreModelVersion(version string) bool {
	return version != "" && len(version) <= 256 && strings.TrimSpace(version) == version
}

func (d genreDetector) request(ctx context.Context, method, path string, body io.Reader, size int64, result any) error {
	endpoint := d.origin.ResolveReference(&url.URL{Path: path})
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return errors.New("build genre detector request")
	}
	if method == http.MethodPost {
		req.ContentLength = size
		req.Header.Set("Content-Type", "audio/mpeg")
		req.Header.Set("Authorization", "Bearer "+d.token)
	}
	res, err := d.client.Do(req)
	if err != nil {
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return &genreDetectorError{reason: "genre detector connection failed or timed out"}
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			captureGenreError(ctx, err, "genre.detector.response_close", map[string]string{
				"detector_http_status": strconv.Itoa(res.StatusCode),
			})
		}
	}()
	if res.StatusCode != http.StatusOK {
		return genreRequestFailure(res)
	}
	payload, err := io.ReadAll(io.LimitReader(res.Body, maxGenreResponseBytes+1))
	if err != nil {
		return &genreDetectorError{reason: "failed to read genre detector response"}
	}
	if len(payload) > maxGenreResponseBytes || json.Unmarshal(payload, result) != nil {
		return errors.New("invalid genre detector response")
	}
	return nil
}

func genreRequestFailure(res *http.Response) *genreDetectorError {
	failure := &genreDetectorError{status: res.StatusCode, reason: "genre detector rejected the request"}
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		failure.reason = "genre detector rejected the service credentials"
	case http.StatusServiceUnavailable, http.StatusTooManyRequests:
		failure.reason = "genre detector is unavailable or at capacity"
		failure.retryAfter = genreRetryAfter(res.Header.Get("Retry-After"), time.Now())
	case http.StatusRequestEntityTooLarge:
		failure.reason = "audio exceeds genre detector limits"
	case http.StatusUnprocessableEntity:
		failure.reason = "audio could not be analyzed by the genre detector"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		failure.reason = "genre detector timed out analyzing audio"
	}
	return failure
}

func genreRetryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if retryAt, err := http.ParseTime(value); err == nil && retryAt.After(now) {
		return retryAt.Sub(now)
	}
	return 0
}

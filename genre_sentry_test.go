package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/getsentry/sentry-go"
)

func TestGenreSentryTrackFailures(t *testing.T) {
	for _, tc := range []struct {
		name, operation, outcome string
		status                   int
		segmented                bool
		wantEvents               int
	}{
		{"probe", "genre.audio.ffprobe", "terminal_failure", 0, false, 1},
		{"probe timeout", "genre.audio.probe", "retry_scheduled", 0, false, 1},
		{"missing audio", "genre.audio.open", "retry_scheduled", 0, false, 1},
		{"empty audio", "genre.audio.inspect", "terminal_failure", 0, false, 1},
		{"decode rejection", "genre.detector.full_track", "terminal_failure", 422, false, 1},
		{"limit rejection", "genre.detector.segment", "terminal_failure", 413, true, 1},
		{"timeout", "genre.detector.segment", "retry_scheduled", 504, true, 1},
		{"unavailable", "genre.detector.full_track", "", 503, false, 1},
		{"rate limit", "genre.detector.full_track", "", 429, false, 1},
		{"connection", "genre.detector.full_track", "", 0, false, 1},
		{"invalid response", "genre.detector.full_track", "", 200, false, 1},
		{"extract failure", "genre.audio.extract", "terminal_failure", 0, true, 2},
		{"validate failure", "genre.audio.validate", "terminal_failure", 0, true, 2},
		{"fallback succeeds", "genre.audio.extract", "retrying_pcm", 0, true, 1},
		{"aggregate invalid", "genre.scores.aggregate", "", 0, true, 1},
		{"exhausted window", "genre.audio.prepare", "terminal_failure", 0, true, 1},
		{"failure persistence", "genre.persistence.failure", "", 0, false, 2},
		{"persistence", "genre.persistence.save", "", 0, false, 1},
		{"cancel", "", "", 0, false, 0},
		{"success", "", "", 0, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub, transport := newSentryTestHub(t)
			ctx, cancel := context.WithCancel(sentry.SetHubOnContext(context.Background(), hub))
			defer cancel()
			store := newTestTrackStore(t)
			t.Cleanup(func() { _ = store.db.Close() })
			store.songsDir = t.TempDir()
			artist, release := seedPlaylistTrackDependencies(t, store)
			item := createGenreTestTrack(t, store, artist, release, 1, "private-source-name")
			switch tc.name {
			case "missing audio":
				if err := os.Remove(filepath.Join(store.songsDir, item.Name+".mp3")); err != nil {
					t.Fatal(err)
				}
			case "empty audio":
				if err := os.WriteFile(filepath.Join(store.songsDir, item.Name+".mp3"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			scoreBody := genreTestScores(t)
			a := newGenreTestAnalysis(t, store, func(_ string) (*http.Response, error) {
				switch tc.name {
				case "connection":
					return nil, errors.New("private upstream error")
				case "cancel":
					cancel()
					return nil, ctx.Err()
				case "persistence", "failure persistence":
					if err := store.db.Close(); err != nil {
						t.Fatal(err)
					}
					if tc.name == "failure persistence" {
						return genreTestResponse(422, "private detector response"), nil
					}
				case "aggregate invalid":
					var result detectorGenreResult
					if err := json.Unmarshal([]byte(scoreBody), &result); err != nil {
						t.Fatal(err)
					}
					result.Genres[1] = result.Genres[0]
					body, err := json.Marshal(result)
					if err != nil {
						t.Fatal(err)
					}
					return genreTestResponse(200, string(body)), nil
				case "invalid response":
					return genreTestResponse(200, "private malformed response"), nil
				}
				if tc.status != 0 {
					resp := genreTestResponse(tc.status, "private detector response")
					resp.Header.Set("Retry-After", "90")
					return resp, nil
				}
				return genreTestResponse(200, scoreBody), nil
			})
			once := false
			mediaCause := classifyGenreMediaExit([]byte("Codec (mjpeg) not on whitelist; private-source-name"), 1)
			a.media = genreTestMedia{
				probeFunc: func(_ context.Context, f *os.File) (genreAudioInfo, error) {
					if filepath.Base(f.Name()) == "segment" {
						if tc.name == "validate failure" {
							return genreAudioInfo{}, mediaCause
						}
						return genreAudioInfo{duration: 119.75, codec: "mp3"}, nil
					}
					if tc.name == "probe" {
						return genreAudioInfo{}, genreStage("genre.audio.ffprobe", mediaCause)
					}
					if tc.name == "probe timeout" {
						return genreAudioInfo{}, context.DeadlineExceeded
					}
					if tc.segmented {
						return genreAudioInfo{duration: 1000, codec: "mp3"}, nil
					}
					return genreAudioInfo{duration: 10, codec: "mp3"}, nil
				},
				extractFunc: func(_ context.Context, _ *os.File, _ genreAudioInfo, _ genreAudioWindow, output string, _ int64, _ bool) error {
					if tc.name == "extract failure" || tc.name == "fallback succeeds" && !once {
						once = true
						return mediaCause
					}
					if tc.name == "exhausted window" {
						return os.WriteFile(output, make([]byte, 17), 0o600)
					}
					return os.WriteFile(output, []byte("segment"), 0o600)
				},
			}

			if tc.name == "exhausted window" {
				a.limits.maxBytes = 16
			}
			_ = a.scan(ctx)
			events := transport.Events()
			if len(events) != tc.wantEvents {
				t.Fatalf("got %d events, want %d", len(events), tc.wantEvents)
			}
			if tc.wantEvents == 0 {
				return
			}
			event := events[len(events)-1]
			for key, want := range map[string]string{
				"component": "genre_analysis", "operation": tc.operation,
				"track_id": strconv.FormatInt(item.ID, 10), "audio_revision": "1",
				"model_version": "discogs-test", "analysis_revision": a.revision,
				"outcome": tc.outcome,
			} {
				if got := event.Tags[key]; got != want {
					t.Errorf("tag %s = %q, want %q", key, got, want)
				}
			}
			if tc.segmented && event.Tags["segment"] != "1" {
				t.Errorf("segment tag: %q", event.Tags["segment"])
			}
			if tc.segmented && tc.status != 0 && (event.Tags["segment_bytes"] != "7" || event.Tags["segment_seconds"] != "119.750") {
				t.Errorf("missing segment measurements: %v", event.Tags)
			}
			if len(event.Fingerprint) < 3 || event.Fingerprint[2] != tc.operation {
				t.Errorf("missing operation fingerprint: %v", event.Fingerprint)
			}
			if tc.status != 0 && tc.name != "invalid response" && event.Tags["detector_http_status"] != strconv.Itoa(tc.status) {
				t.Errorf("detector status tag: %q", event.Tags["detector_http_status"])
			}
			if tc.name == "connection" && event.Tags["detector_http_status"] != "0" {
				t.Errorf("connection status tag: %q", event.Tags["detector_http_status"])
			}
			if tc.name == "probe" || tc.name == "extract failure" || tc.name == "validate failure" || tc.name == "fallback succeeds" {
				if event.Tags["media_error"] != "not_on_whitelist" || event.Tags["media_exit_code"] != "1" || event.Tags["media_codec"] != "mjpeg" {
					t.Errorf("missing media diagnostics: %v", event.Tags)
				}
			}
			if tc.wantEvents == 2 && tc.name != "failure persistence" && events[0].Tags["outcome"] != "retrying_pcm" {
				t.Errorf("missing recovered-attempt report: %v", events[0].Tags)
			}
			if tc.name == "failure persistence" && events[0].Tags["outcome"] != "terminal_failure" {
				t.Errorf("missing original failure report: %v", events[0].Tags)
			}
			if tc.name == "rate limit" && event.Tags["detector_retry_after"] != "1m30s" {
				t.Errorf("missing Retry-After: %v", event.Tags)
			}
			for _, event := range events {
				data, err := json.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{"private-source-name", "private detector response", "private malformed response", "private upstream error", "test-token"} {
					if strings.Contains(string(data), secret) {
						t.Errorf("event exposed %q", secret)
					}
				}
			}
		})
	}
}

func TestGenreSentryScanFailures(t *testing.T) {
	for _, tc := range []struct {
		name, operation string
		status          int
	}{
		{"unavailable", "genre.detector.health", 503},
		{"rate limited", "genre.detector.health", 429},
		{"network", "genre.detector.health", 0},
		{"malformed health", "genre.detector.health", 200},
		{"database selection", "genre.scan.select", 0},
		{"panic", "genre.scan.panic", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub, transport := newSentryTestHub(t)
			ctx := sentry.SetHubOnContext(context.Background(), hub)
			store := newTestTrackStore(t)
			t.Cleanup(func() { _ = store.db.Close() })
			a := newGenreTestAnalysis(t, store, func(string) (*http.Response, error) {
				t.Fatal("unexpected analysis request")
				return nil, nil
			})
			a.detector.client.Transport = genreTestTransport(func(req *http.Request) (*http.Response, error) {
				switch tc.name {
				case "database selection":
					if err := store.db.Close(); err != nil {
						t.Fatal(err)
					}
					return genreTestResponse(200, `{"status":"ready","model_version":"discogs-test"}`), nil
				case "panic":
					panic("private panic content")
				case "network":
					return nil, errors.New("unavailable")
				default:
					return genreTestResponse(tc.status, "malformed"), nil
				}
			})
			if err := a.scan(ctx); err == nil {
				t.Fatal("expected scan failure")
			}
			events := transport.Events()
			if len(events) != 1 || events[0].Tags["operation"] != tc.operation || events[0].Tags["component"] != "genre_analysis" {
				t.Fatalf("unexpected events: %+v", events)
			}
			if events[0].Tags["track_id"] != "" {
				t.Fatalf("scan event leaked track context: %v", events[0].Tags)
			}
		})
	}
}

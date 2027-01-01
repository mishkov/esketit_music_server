package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type genreTestTransport func(*http.Request) (*http.Response, error)

func (f genreTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// These existing worker tests use small marker files to identify requests.
// Real probing/extraction is exercised separately with generated audio fixtures.
type genreTestMedia struct {
	probeFunc   func(context.Context, *os.File) (genreAudioInfo, error)
	extractFunc func(context.Context, *os.File, genreAudioInfo, genreAudioWindow, string, int64, bool) error
}

func (m genreTestMedia) probe(ctx context.Context, file *os.File) (genreAudioInfo, error) {
	if m.probeFunc != nil {
		return m.probeFunc(ctx, file)
	}
	return genreAudioInfo{duration: 10, codec: "mp3"}, nil
}

func (m genreTestMedia) measureSegment(ctx context.Context, file *os.File, _ float64) (float64, error) {
	info, err := m.probe(ctx, file)
	return info.duration, err
}

func (m genreTestMedia) extract(ctx context.Context, file *os.File, info genreAudioInfo, window genreAudioWindow, output string, maxBytes int64, fallback bool) error {
	return m.extractFunc(ctx, file, info, window, output, maxBytes, fallback)
}

func newGenreTestAnalysis(t *testing.T, store *trackStore, reply func(string) (*http.Response, error)) *genreAnalysis {
	t.Helper()
	t.Setenv("GENRE_SERVICE_URL", "http://detector:8080")
	t.Setenv("GENRE_SERVICE_TOKEN", "test-token")
	t.Setenv("GENRE_SCAN_INTERVAL", "30s")
	t.Setenv("GENRE_ANALYSIS_REVISION", "test-revision")
	t.Setenv("GENRE_MAX_INPUT_BYTES", "")
	t.Setenv("GENRE_MAX_AUDIO_SECONDS", "")

	analysis, err := loadGenreAnalysis(store)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.interval != 30*time.Second {
		t.Fatalf("scan interval = %s", analysis.interval)
	}
	store.genreAnalysisRevision = analysis.revision
	analysis.media = genreTestMedia{}
	analysis.detector.client.Transport = genreTestTransport(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/healthz":
			return genreTestResponse(http.StatusOK, `{"status":"ready","model_version":"discogs-test"}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/v1/detect-genre":
			if req.Header.Get("Authorization") != "Bearer test-token" || req.Header.Get("Content-Type") != "audio/mpeg" {
				t.Fatal("inference request is missing its service authentication or MP3 content type")
			}
			defer req.Body.Close()
			audio, err := io.ReadAll(req.Body)
			if err != nil || req.ContentLength != int64(len(audio)) {
				t.Fatalf("read input: size %d, Content-Length %d, error %v", len(audio), req.ContentLength, err)
			}
			return reply(string(audio))
		default:
			t.Fatalf("unexpected detector request %s %s", req.Method, req.URL.Path)
			return nil, nil
		}
	})
	return analysis
}

func genreTestResponse(status int, content string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(content)), Header: make(http.Header)}
}

func genreTestScores(t *testing.T) string {
	t.Helper()
	result := detectorGenreResult{ModelVersion: "discogs-test"}
	for i := 0; i < genreLabelCount; i++ {
		score := float64(i) / genreLabelCount
		result.Genres = append(result.Genres, detectorGenre{Label: fmt.Sprintf("Genre---%03d", i), Score: &score})
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func createGenreTestTrack(t *testing.T, store *trackStore, artist author, release album, number int, name string) track {
	t.Helper()
	path := name + ".mp3"
	if err := os.WriteFile(filepath.Join(store.songsDir, path), []byte(name), 0o600); err != nil {
		t.Fatal(err)
	}
	item, err := store.create(upsertTrackRequest{
		Name: name, AuthorIDs: []int64{artist.ID}, AlbumID: release.ID,
		TrackNumber: number, AudioFilePath: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func TestGenreAnalysisStoresVectorAndExposesRankedGenres(t *testing.T) {
	store := newTestTrackStore(t)
	t.Cleanup(func() { _ = store.db.Close() })
	store.songsDir = t.TempDir()
	artist, release := seedPlaylistTrackDependencies(t, store)
	item := createGenreTestTrack(t, store, artist, release, 1, "Genre test")
	result := genreTestScores(t)
	requests := 0
	analysis := newGenreTestAnalysis(t, store, func(audio string) (*http.Response, error) {
		requests++
		if audio != item.Name {
			t.Fatalf("wrong audio body %q", audio)
		}
		return genreTestResponse(http.StatusOK, result), nil
	})
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := analysis.scan(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if requests != 1 {
		t.Fatalf("detector calls = %d, want one for an already-current track", requests)
	}

	var bytes int
	var version, revision string
	if err := store.db.QueryRow(`SELECT length(scores), model_version, analysis_revision FROM track_genre_analyses WHERE track_id = ?`, item.ID).
		Scan(&bytes, &version, &revision); err != nil || bytes != 1600 || version != "discogs-test" || revision != analysis.revision {
		t.Fatalf("stored genre vector: bytes %d, model %q, revision %q, error %v", bytes, version, revision, err)
	}

	resp := httptest.NewRecorder()
	getTrackByIDHandler(store, nil)(resp, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/tracks/%d", item.ID), nil))
	var detail trackResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &detail); err != nil || resp.Code != http.StatusOK {
		t.Fatalf("track details HTTP %d: %s (%v)", resp.Code, resp.Body, err)
	}
	if detail.GenreAnalysisStatus != "ready" || len(detail.Genres) != 5 || detail.Genres[0].Label != "Genre---399" ||
		detail.Genres[0].Score == nil || *detail.Genres[0].Score != float32(399.0/400) {
		t.Fatalf("unexpected track genres: %+v", detail)
	}

	page, err := store.listTrackResponses(0, trackListFilter{Page: 1, PageSize: 10})
	if err != nil || len(page.Items) != 1 || len(page.Items[0].Genres) != 5 || page.Items[0].GenreAnalysisStatus != "" {
		t.Fatalf("track list: %+v, %v", page, err)
	}
	search, err := store.search(0, searchListFilter{Page: 1, PageSize: 10, Query: item.Name})
	if err != nil || len(search.Items) != 1 || search.Items[0].Track == nil || len(search.Items[0].Track.Genres) != 5 {
		t.Fatalf("track search: %+v, %v", search, err)
	}

	for _, version := range []struct{ model, revision string }{
		{"discogs-next-model", analysis.revision},
		{"discogs-test", "next-revision"},
	} {
		pending, err := newDomainRepositories(store.db).genres.tracksDueForGenreAnalysis(ctx, version.model, version.revision, time.Now(), 10)
		if err != nil || len(pending) != 1 || pending[0].ID != item.ID {
			t.Fatalf("versioned pending tracks: %+v, %v", pending, err)
		}
	}
}

func TestGenreAnalysisResumesAfterUnavailableDetectorAndSkipsRejectedAudio(t *testing.T) {
	store := newTestTrackStore(t)
	t.Cleanup(func() { _ = store.db.Close() })
	store.songsDir = t.TempDir()
	artist, release := seedPlaylistTrackDependencies(t, store)
	rejected := createGenreTestTrack(t, store, artist, release, 1, "rejected")
	good := createGenreTestTrack(t, store, artist, release, 2, "good")

	result, calls := genreTestScores(t), 0
	analysis := newGenreTestAnalysis(t, store, func(audio string) (*http.Response, error) {
		calls++
		if calls == 1 {
			resp := genreTestResponse(http.StatusServiceUnavailable, "")
			resp.Header.Set("Retry-After", "90")
			return resp, nil
		}
		if audio == rejected.Name {
			return genreTestResponse(http.StatusUnprocessableEntity, `{"error":{"code":"invalid_audio"}}`), nil
		}
		return genreTestResponse(http.StatusOK, result), nil
	})
	ctx := context.Background()
	var upstream *genreDetectorError
	if err := analysis.scan(ctx); !errors.As(err, &upstream) || upstream.retryAfter != 90*time.Second || calls != 1 {
		t.Fatalf("expected one attempt and service-wide retry delay, calls %d, error %v", calls, err)
	}
	for i := 0; i < 2; i++ {
		if err := analysis.scan(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 3 {
		t.Fatalf("expected two additional requests after recovery, got %d", calls)
	}
	goodTrack, found, err := store.getTrackResponse(good.ID, 0)
	if err != nil || !found || goodTrack.GenreAnalysisStatus != "ready" {
		t.Fatalf("recovered track: %+v, %v", goodTrack, err)
	}
	badTrack, found, err := store.getTrackResponse(rejected.ID, 0)
	if err != nil || !found || badTrack.GenreAnalysisStatus != "unavailable" || badTrack.Genres == nil || len(badTrack.Genres) != 0 {
		t.Fatalf("rejected track: %+v, %v", badTrack, err)
	}
}

func TestGenreAnalysisDiscardsResultIfAudioChangesDuringInference(t *testing.T) {
	store := newTestTrackStore(t)
	t.Cleanup(func() { _ = store.db.Close() })
	store.songsDir = t.TempDir()
	artist, release := seedPlaylistTrackDependencies(t, store)
	item := createGenreTestTrack(t, store, artist, release, 1, "changing")
	result := genreTestScores(t)

	analysis := newGenreTestAnalysis(t, store, func(_ string) (*http.Response, error) {
		for _, path := range []string{"/api/songs/temporary.mp3", item.AudioFilePath} {
			if _, err := store.db.Exec(`UPDATE tracks SET audio_file_path = ? WHERE id = ?`, path, item.ID); err != nil {
				t.Fatal(err)
			}
		}
		return genreTestResponse(http.StatusOK, result), nil
	})
	if err := analysis.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	detail, found, err := store.getTrackResponse(item.ID, 0)
	if err != nil || !found || len(detail.Genres) != 0 || detail.GenreAnalysisStatus != "pending" {
		t.Fatalf("stale result was published: %+v, %v", detail, err)
	}
}

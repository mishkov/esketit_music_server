package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSimilarTracksEndpointRanksCurrentPublishedMatches(t *testing.T) {
	store := newTestTrackStore(t)
	t.Cleanup(func() { _ = store.db.Close() })
	artist, release := seedPlaylistTrackDependencies(t, store)
	ctx := context.Background()
	nextNumber := 0

	model := "genre-model"
	labels := make([]string, genreLabelCount)
	for i := range labels {
		labels[i] = fmt.Sprintf("Genre---%03d", i)
	}
	dictionary, err := json.Marshal(labels)
	if err != nil {
		t.Fatal(err)
	}
	addTrack := func(version string, scores ...float32) int64 {
		t.Helper()
		nextNumber++
		name := fmt.Sprintf("Track %d", nextNumber)
		item, err := store.create(upsertTrackRequest{
			Name: name, AuthorIDs: []int64{artist.ID}, AlbumID: release.ID,
			TrackNumber: nextNumber, AudioFilePath: fmt.Sprintf("track-%d.mp3", nextNumber),
		})
		if err != nil {
			t.Fatal(err)
		}
		if version != "" {
			vector := make([]byte, genreLabelCount*4)
			for i, score := range scores {
				binary.LittleEndian.PutUint32(vector[i*4:], math.Float32bits(score))
			}
			key := trackGenreAnalysisKey{
				genreAudioTarget: genreAudioTarget{trackAudioReference: trackAudioReference{ID: item.ID}, audioRevision: 1},
				modelVersion:     version, revision: "v1",
			}
			err := store.unitOfWork.WithinTransaction(ctx, func(repos domainRepositories) error {
				return repos.genres.saveTrackGenreAnalysis(ctx, key, dictionary, vector, time.Now())
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		return item.ID
	}

	source := addTrack(model, 1, 0.25, 0)
	best := addTrack(model, 0.5, 0.125, 0)
	next := addTrack(model, 0.8, 0.6, 0)
	hidden := addTrack(model, 1, 0.25, 0)
	stale := addTrack(model, 1, 0.25, 0)
	otherModel := addTrack("different-model", 1, 0.25, 0)
	noOverlap := addTrack(model, 0, 0, 1)
	pending := addTrack("")
	owner, err := store.createUser("genre-editor@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE tracks SET publication_status = 'pending_review', requested_by_user_id = ? WHERE id = ?`, owner.ID, hidden); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE tracks SET audio_file_path = '/api/songs/changed.mp3' WHERE id = ?`, stale); err != nil {
		t.Fatal(err)
	}
	firstTie := addTrack(model, 0, 1, 1)
	for i := 1; i < similarTrackLimit; i++ {
		addTrack(model, 0, 1, 1)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /api/tracks/", getTrackByRouteHandler(store, nil))
	mux.HandleFunc("GET /api/tracks/{id}/similar", similarTracksHandler(store, nil))
	get := func(id string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tracks/"+id+"/similar", nil))
		return response
	}
	response := get(fmt.Sprint(source))
	var items []similarTrackResponse
	if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil || response.Code != http.StatusOK {
		t.Fatalf("similar tracks HTTP %d: %s (%v)", response.Code, response.Body, err)
	}
	if len(items) != similarTrackLimit {
		t.Fatalf("similar tracks count = %d, want %d", len(items), similarTrackLimit)
	}
	if items[0].ID != best || math.Abs(items[0].SimilarityScore-1) > 1e-9 || items[1].ID != next || items[2].ID != firstTie {
		t.Fatalf("top three matches = %+v", items[:3])
	}
	for i, item := range items {
		switch item.ID {
		case source, hidden, stale, otherModel, noOverlap, pending:
			t.Fatalf("ineligible match %d was returned", item.ID)
		}
		if i >= 3 && (items[i-1].SimilarityScore != item.SimilarityScore || items[i-1].ID >= item.ID) {
			t.Fatalf("equal scores must be ordered by track ID at index %d", i)
		}
	}
	response = get(fmt.Sprint(pending))
	if response.Code != http.StatusOK || response.Body.String() != "[]\n" {
		t.Fatalf("track without scores HTTP %d: %s", response.Code, response.Body)
	}
	response = get(fmt.Sprint(hidden))
	if response.Code != http.StatusNotFound {
		t.Fatalf("private track HTTP %d, want 404", response.Code)
	}
	response = get("invalid")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid track ID HTTP %d, want 400", response.Code)
	}
}

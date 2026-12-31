package main

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestMCPLyricsApplicabilityWorkflow(t *testing.T) {
	svc, owner := newMCPTestService(t)
	s := svc.store
	a, _, artist := trackNumberFixture(t, s)
	id, second, third := a.TrackIDs[0], a.TrackIDs[1], a.TrackIDs[2]
	reviewer := mustCreateCatalogTestUser(t, s, "applicability-reviewer@example.com")
	read := func(want bool) {
		t.Helper()
		entity := callMCP(t, svc, "get_catalog_item", map[string]any{"entityType": "track", "entityId": id})
		if entity["isLyricsApplicable"] != want {
			t.Fatalf("catalog: %v, want applicability %v", entity, want)
		}
		item, found, err := s.get(id)
		if err != nil || !found || toTrackResponse(item, false, true).IsLyricsApplicable != want {
			t.Fatalf("track: %+v, found=%v, error=%v", item, found, err)
		}
	}
	approve := func(proposal map[string]any) {
		t.Helper()
		lease, err := s.acquireCatalogReviewLease(reviewer.ID, owner.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.approveCatalogSubmission(reviewer.ID, mcpID(proposal, "id"), lease.LeaseToken); err != nil {
			t.Fatal(err)
		}
	}
	read(true)
	proposal := callMCP(t, svc, "submit_track_update", map[string]any{"requestId": "classify", "trackId": id, "isLyricsApplicable": false})
	if proposal["status"] != catalogSubmissionStatusPendingReview {
		t.Fatalf("unexpected status: %v", proposal)
	}
	entity := proposal["entity"].(map[string]any)
	if entity["before"].(map[string]any)["isLyricsApplicable"] != true ||
		entity["after"].(map[string]any)["isLyricsApplicable"] != false {
		t.Fatalf("unexpected proposal: %v", entity)
	}
	read(true)
	args := map[string]any{"lyricsStatus": "not_synced", "authorId": artist.ID, "albumId": a.ID, "limit": 1}
	page := assertMCPMissingLyricsPage(t, svc, args, []int64{second}, 2, true)
	args["afterTrackId"] = page["nextAfterTrackId"]
	assertMCPMissingLyricsPage(t, svc, args, []int64{third}, 2, false)
	delete(args, "afterTrackId")
	args["excludePending"] = false
	assertMCPMissingLyricsPage(t, svc, args, []int64{id}, 3, true)
	approve(proposal)
	read(false)
	delete(args, "excludePending")
	for _, status := range []string{"none", "not_synced"} {
		args["lyricsStatus"] = status
		assertMCPMissingLyricsPage(t, svc, args, []int64{second}, 2, true)
		args["lyricsApplicableOnly"] = false
		page := assertMCPMissingLyricsPage(t, svc, args, []int64{id}, 3, true)
		if page["items"].([]any)[0].(map[string]any)["isLyricsApplicable"] != false {
			t.Fatalf("missing classification in audit: %v", page)
		}
		delete(args, "lyricsApplicableOnly")
	}
	if _, _, err := s.upsertLyrics(id, *syncedSubmissionLyrics()); !errors.Is(err, errInvalidLyricsPayload) {
		t.Fatalf("direct lyrics write: %v", err)
	}
	if err := updateTestCall(svc, "submit_track_lyrics", map[string]any{"requestId": "invalid-lyrics", "trackId": id, "lyrics": syncedSubmissionLyrics()}); !errors.Is(err, errInvalidLyricsPayload) {
		t.Fatalf("standalone lyrics proposal: %v", err)
	}
	// Re-enable lyrics and supply them in the same reviewed change.
	approve(callMCP(t, svc, "submit_track_update", map[string]any{"requestId": "restore", "trackId": id, "isLyricsApplicable": true, "lyrics": syncedSubmissionLyrics()}))
	read(true)
	if actual, err := s.getLyrics(id); err != nil || actual.Type != lyricsTypeSynced {
		t.Fatalf("lyrics: %+v %v", actual, err)
	}
	if err := updateTestCall(svc, "submit_track_update", map[string]any{"requestId": "conflict", "trackId": id, "isLyricsApplicable": false}); !errors.Is(err, errInvalidLyricsPayload) {
		t.Fatalf("conflicting proposal: %v", err)
	}
	// Explicit removal and classification are applied atomically.
	approve(callMCP(t, svc, "submit_track_update", map[string]any{"requestId": "remove", "trackId": id, "isLyricsApplicable": false, "lyrics": nil}))
	read(false)
	if _, err := s.getLyrics(id); !errors.Is(err, errLyricsNotFound) {
		t.Fatalf("lyrics were not removed: %v", err)
	}
	for _, invalid := range []any{nil, "false", 0} {
		raw, _ := json.Marshal(map[string]any{"lyricsStatus": "none", "lyricsApplicableOnly": invalid})
		_, err := svc.call(context.Background(), "list_tracks_missing_lyrics", raw, false)
		var problem *mcpProblem
		if !errors.As(err, &problem) || problem.Code != "invalid_input" || len(problem.Fields) != 1 || problem.Fields[0] != "lyricsApplicableOnly" {
			t.Errorf("invalid filter %v: %v", invalid, err)
		}
	}
}

func TestMCPLyricsApplicabilityPendingCreationAndCorrection(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required for MP3 validation")
	}
	svc, owner := newMCPTestService(t)
	a, _, artist := trackNumberFixture(t, svc.store)
	args := map[string]any{
		"requestId": "conflicting-create", "name": "Recording", "authorIds": []int64{artist.ID},
		"albumId": a.ID, "trackNumber": 4, "audioUploadToken": trackUpdateTestAudio(t, svc, "original-applicability"),
		"isLyricsApplicable": false, "lyrics": syncedSubmissionLyrics(),
	}
	if err := updateTestCall(svc, "submit_track", args); !errors.Is(err, errInvalidLyricsPayload) {
		t.Fatalf("conflicting creation: %v", err)
	}
	delete(args, "lyrics")
	args["requestId"] = "create"
	created := callMCP(t, svc, "submit_track", args)
	check := func(response map[string]any, want bool) {
		t.Helper()
		if response["entity"].(map[string]any)["isLyricsApplicable"] != want {
			t.Fatalf("submission: %v, want applicability %v", response, want)
		}
	}
	check(created, false)
	reviewer := mustCreateCatalogTestUser(t, svc.store, "pending-applicability-reviewer@example.com")
	lease, err := svc.store.acquireCatalogReviewLease(reviewer.ID, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := svc.store.requestCatalogSubmissionChanges(reviewer.ID, mcpID(created, "submissionId"), lease.LeaseToken, catalogReviewDecisionRequest{Message: "Correct recording"})
	if err != nil {
		t.Fatal(err)
	}
	patch := map[string]any{"requestId": "rename", "submissionId": sub.ID, "expectedRevision": sub.Revision, "name": "Corrected title"}
	updated := callMCP(t, svc, "update_track_submission", patch)
	check(updated, false)
	patch = map[string]any{"requestId": "replace", "submissionId": sub.ID, "expectedRevision": updated["revision"], "audioUploadToken": trackUpdateTestAudio(t, svc, "replacement-applicability")}
	updated = callMCP(t, svc, "update_track_submission", patch)
	check(updated, true)
	patch = map[string]any{"requestId": "replace-confirmed", "submissionId": sub.ID, "expectedRevision": updated["revision"], "audioUploadToken": trackUpdateTestAudio(t, svc, "confirmed-applicability"), "isLyricsApplicable": false}
	updated = callMCP(t, svc, "update_track_submission", patch)
	check(updated, false)
	callMCP(t, svc, "resubmit_submission", map[string]any{"requestId": "resubmit", "submissionId": sub.ID, "expectedRevision": updated["revision"]})
	if _, err := svc.store.approveCatalogSubmission(reviewer.ID, sub.ID, lease.LeaseToken); err != nil {
		t.Fatal(err)
	}
	item, found, err := svc.store.get(mcpID(created, "entityId"))
	if err != nil || !found || item.IsLyricsApplicable || item.PublicationStatus != catalogPublicationPublished {
		t.Fatalf("published track: %+v, found=%v, error=%v", item, found, err)
	}
}

func TestMCPLyricsApplicabilityAudioReset(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required for MP3 validation")
	}
	svc, owner := newMCPTestService(t)
	a, _, _ := trackNumberFixture(t, svc.store)
	id := a.TrackIDs[0]
	grantMCPAutoApproval(t, svc, owner.ID)
	for _, tc := range []struct {
		key   string
		patch map[string]any
		want  bool
	}{
		{"classify", map[string]any{"isLyricsApplicable": false}, false},
		{"rename", map[string]any{"name": "New title"}, false},
		{"replace", map[string]any{"audioUploadToken": trackUpdateTestAudio(t, svc, "reset-applicability")}, true},
		{"confirmed-replace", map[string]any{"audioUploadToken": trackUpdateTestAudio(t, svc, "explicit-applicability"), "isLyricsApplicable": false}, false},
	} {
		tc.patch["requestId"] = tc.key
		tc.patch["trackId"] = id
		sub := callMCP(t, svc, "submit_track_update", tc.patch)
		if sub["status"] != catalogSubmissionStatusApproved {
			t.Fatalf("%s: unexpected proposal status: %v", tc.key, sub)
		}
		item, found, err := svc.store.get(id)
		if err != nil || !found || item.IsLyricsApplicable != tc.want {
			t.Fatalf("%s: %+v, found=%v, error=%v", tc.key, item, found, err)
		}
	}
}

func TestLyricsApplicabilityMigration(t *testing.T) {
	db, err := openSQLiteDB(filepath.Join(t.TempDir(), "upgrade.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	migrations := defaultSchemaMigrations()
	if err := runSQLiteMigrations(ctx, db, migrations[:20]); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`INSERT INTO authors(id,current_name,photos_json) VALUES(1,'Artist','[]')`,
		`INSERT INTO albums(id,title,cover_image_path,author_ids_json,release_date,is_published,additional_info_json) VALUES(1,'Album','','[1]','2026-01-01T00:00:00Z',1,'[]')`,
		`INSERT INTO tracks(id,name,author_ids_json,album_id,track_number,audio_file_path,additional_info_json,source_metadata_json,created_at) VALUES(1,'Recording','[1]',1,1,'/songs/one.mp3','[]','[]','2026-01-01T00:00:00Z'),(2,'Other','[1]',1,2,'/songs/two.mp3','[]','[]','2026-01-01T00:00:00Z')`,
		`INSERT INTO lyrics(id,track_id,type,plain_text,is_verified,created_at,updated_at,lines_json) VALUES(1,1,'plain','Example',0,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','[]')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if err := runSQLiteMigrations(ctx, db, migrations); err != nil {
		t.Fatal(err)
	}
	repos := newDomainRepositories(db)
	for _, id := range []int64{1, 2} {
		item, found, err := repos.catalog.FindTrackByID(ctx, id)
		if err != nil || !found || !item.IsLyricsApplicable {
			t.Fatalf("legacy track: %+v, found=%v, error=%v", item, found, err)
		}
	}
	if _, err := db.Exec("UPDATE tracks SET is_lyrics_applicable=0 WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"UPDATE tracks SET is_lyrics_applicable=0 WHERE id=1",
		"UPDATE tracks SET is_lyrics_applicable=2 WHERE id=2",
		"UPDATE lyrics SET track_id=2 WHERE track_id=1",
		`INSERT INTO lyrics(id,track_id,type,plain_text,is_verified,created_at,updated_at,lines_json) VALUES(2,2,'plain','Example',0,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','[]')`,
	} {
		if _, err := db.Exec(query); err == nil {
			t.Fatalf("invalid database write succeeded: %s", query)
		}
	}
	// Historical proposals must not become stale because a new field was
	// missing from their snapshots, nor lose the embedded lyrics.
	var legacy trackUpdateState
	if err := json.Unmarshal([]byte(`{"id":1,"lyrics":{"type":"plain","plainText":"Example"}}`), &legacy); err != nil || !legacy.IsLyricsApplicable || legacy.Lyrics == nil {
		t.Fatalf("legacy proposal state: %+v %v", legacy, err)
	}
	legacy.IsLyricsApplicable = false
	legacy.Lyrics = nil
	encoded, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var decoded trackUpdateState
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded.IsLyricsApplicable {
		t.Fatalf("explicit false lost: %+v %v", decoded, err)
	}
}

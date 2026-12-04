package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMCPNewCatalogSubmissionsAutoApprove(t *testing.T) {
	s, owner := newMCPTestService(t)
	grantMCPAutoApproval(t, s, owner.ID)

	checkApproved := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		sub := callMCP(t, s, tool, args)
		entity := sub["entity"].(map[string]any)
		if sub["status"] != catalogSubmissionStatusApproved || sub["decidedAt"] == nil ||
			sub["decidedByUserId"] != nil || entity["publicationStatus"] != catalogPublicationPublished {
			t.Fatalf("%s decision = %v", tool, sub)
		}
		if retry := callMCP(t, s, tool, args); !reflect.DeepEqual(retry, sub) {
			t.Fatalf("%s retry changed the decision receipt: %v", tool, retry)
		}
		return sub
	}

	artist := checkApproved("submit_author", map[string]any{"requestId": "author", "currentName": "Artist"})
	authors := []int64{mcpID(artist, "entityId")}
	cover := uploadMCP(t, s, "album_cover", "cover", "cover.png", catalogTestPNG(t, 2, 2))
	album := checkApproved("submit_album", map[string]any{
		"requestId": "album", "title": "Album", "releaseDate": "2026-01-01T00:00:00Z",
		"authorIds": authors, "coverUploadToken": cover["uploadToken"],
	})
	if entity := album["entity"].(map[string]any); entity["isPublished"] != true || entity["coverImagePath"] == "" {
		t.Fatalf("album release state = %v", entity)
	}

	token := trackUpdateTestAudio(t, s, "audio")
	sub := checkApproved("submit_track", map[string]any{
		"requestId": "track", "name": "Recording", "authorIds": authors, "trackNumber": 1,
		"albumId": mcpID(album, "entityId"), "audioUploadToken": token,
	})
	path := sub["entity"].(map[string]any)["audioFilePath"].(string)
	name, ok := extractReferencedSongFileName(path)
	if !ok || filepath.Ext(name) != ".mp3" {
		t.Fatalf("published audio path = %q", path)
	}
	if _, err := os.Stat(filepath.Join(s.store.songsDir, name)); err != nil {
		t.Fatal(err)
	}
	if staged, err := os.ReadDir(s.store.catalogSubmissionAudioDir()); err != nil || len(staged) != 0 {
		t.Fatalf("staged files after approval = %v, %v", staged, err)
	}
	if upload := callMCP(t, s, "get_upload", map[string]any{"uploadToken": token}); mcpID(upload, "claimedSubmissionId") != mcpID(sub, "submissionId") {
		t.Fatalf("audio upload claim = %v", upload)
	}
}

func TestMCPAutoApprovalLeavesPendingDependenciesInReview(t *testing.T) {
	s, owner := newMCPTestService(t)
	artist := callMCP(t, s, "submit_author", map[string]any{"requestId": "author", "currentName": "Artist"})
	if artist["status"] != catalogSubmissionStatusPendingReview {
		t.Fatalf("author submitted without auto-approval = %v", artist)
	}

	grantMCPAutoApproval(t, s, owner.ID)
	authorID := mcpID(artist, "entityId")
	album := callMCP(t, s, "submit_album", map[string]any{
		"requestId": "album", "title": "Album", "releaseDate": "2026-01-01T00:00:00Z", "authorIds": []int64{authorID},
	})
	sub := callMCP(t, s, "submit_track", map[string]any{
		"requestId": "track", "name": "Recording", "authorIds": []int64{authorID}, "trackNumber": 1,
		"albumId": mcpID(album, "entityId"), "audioUploadToken": trackUpdateTestAudio(t, s, "audio"),
	})
	for _, submission := range []struct {
		result          map[string]any
		dependencyCount int
	}{{album, 1}, {sub, 2}} {
		if submission.result["status"] != catalogSubmissionStatusPendingReview || submission.result["decidedAt"] != nil {
			t.Fatalf("dependent submission decision = %v", submission.result)
		}
		dependencies := submission.result["dependencies"].([]any)
		if len(dependencies) != submission.dependencyCount {
			t.Fatalf("dependencies = %v", dependencies)
		}
		for _, dependency := range dependencies {
			if dependency.(map[string]any)["status"] != catalogSubmissionStatusPendingReview {
				t.Fatalf("dependency = %v", dependency)
			}
		}
	}
	reviewer := mustCreateCatalogTestUser(t, s.store, "dependency-reviewer@example.com")
	lease, err := s.store.acquireCatalogReviewLease(reviewer.ID, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]map[string]any{{artist, album}, {album, sub}} {
		if _, err := s.store.approveCatalogSubmission(reviewer.ID, mcpID(pair[0], "submissionId"), lease.LeaseToken); err != nil {
			t.Fatal(err)
		}
		waiting := callMCP(t, s, "get_submission", map[string]any{"submissionId": mcpID(pair[1], "submissionId")})
		if waiting["status"] != catalogSubmissionStatusPendingReview {
			t.Fatalf("dependency approval changed existing submission: %v", waiting)
		}
	}
	if _, err := s.store.approveCatalogSubmission(reviewer.ID, mcpID(sub, "submissionId"), lease.LeaseToken); err != nil {
		t.Fatalf("normal review could not publish the staged track: %v", err)
	}
}

func TestMCPNewTrackAutoApprovalRollsBackOnReceiptFailure(t *testing.T) {
	s, owner := newMCPTestService(t)
	grantMCPAutoApproval(t, s, owner.ID)
	record, _, artist := trackNumberFixture(t, s.store)
	token := trackUpdateTestAudio(t, s, "audio")
	args := map[string]any{
		"requestId": "track", "name": "Recording", "authorIds": []int64{artist.ID},
		"trackNumber": fixtureNextTrackNumber(t, s.store, record.ID), "albumId": record.ID, "audioUploadToken": token,
	}
	before, err := os.ReadDir(s.store.songsDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`CREATE TRIGGER fail_mcp_receipt BEFORE INSERT ON mcp_requests
		BEGIN SELECT RAISE(ABORT, 'receipt unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if err := updateTestCall(s, "submit_track", args); err == nil {
		t.Fatal("expected receipt insertion failure")
	}
	if files, err := os.ReadDir(s.store.songsDir); err != nil || len(files) != len(before) {
		t.Fatalf("failed approval left published audio: %v, %v", files, err)
	}
	after, _, err := s.store.getAlbum(record.ID)
	if err != nil || record.OrderRevision != after.OrderRevision || !reflect.DeepEqual(record.TrackIDs, after.TrackIDs) {
		t.Fatalf("failed approval changed album membership: %v, %v", after.TrackIDs, err)
	}
	if upload := callMCP(t, s, "get_upload", map[string]any{"uploadToken": token}); upload["claimedSubmissionId"] != nil {
		t.Fatalf("failed approval claimed the upload: %v", upload)
	}
	if _, err := s.store.db.Exec("DROP TRIGGER fail_mcp_receipt"); err != nil {
		t.Fatal(err)
	}
	if sub := callMCP(t, s, "submit_track", args); sub["status"] != catalogSubmissionStatusApproved {
		t.Fatalf("retry decision = %v", sub)
	}

	args["requestId"] = "duplicate-number"
	args["audioUploadToken"] = trackUpdateTestAudio(t, s, "duplicate-audio")
	if err := updateTestCall(s, "submit_track", args); !errors.Is(err, errTrackNumberConflict) {
		t.Fatalf("invalid track submission error = %v", err)
	}
}

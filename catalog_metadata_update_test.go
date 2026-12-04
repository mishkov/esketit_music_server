package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func grantMCPUpdateAutoApproval(t *testing.T, s *mcpService, userID int64) {
	t.Helper()
	admin, err := s.store.createAccessRole(1, upsertAccessRoleRequest{Name: "Trusted MCP editor"})
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := s.store.db.QueryRow("SELECT id FROM permissions WHERE code = ?", permissionCatalogAutoApprove).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.replaceRolePermissions(1, admin.ID, []int64{id}); err != nil {
		t.Fatal(err)
	}
	profile, err := s.store.getUserAccessProfile(userID)
	if err != nil {
		t.Fatal(err)
	}
	roles := []int64{admin.ID}
	for _, role := range profile.Roles {
		roles = append(roles, role.ID)
	}
	if _, err := s.store.replaceUserRoles(1, userID, roles); err != nil {
		t.Fatal(err)
	}
}

func TestMCPPublishedMetadataUpdateReview(t *testing.T) {
	s, owner := newMCPTestService(t)
	record, _, artist := trackNumberFixture(t, s.store)
	authorUpdate := callMCP(t, s, "submit_author_update", map[string]any{
		"requestId": "author-update", "authorId": artist.ID, "currentName": "Proposed name",
	})
	albumUpdate := callMCP(t, s, "submit_album_update", map[string]any{
		"requestId": "album-update", "albumId": record.ID, "title": "Proposed title",
	})
	for _, submission := range []map[string]any{authorUpdate, albumUpdate} {
		if submission["status"] != catalogSubmissionStatusPendingReview {
			t.Fatalf("unexpected status: %v", submission)
		}
	}
	gotAuthor, _, _ := s.store.getAuthor(artist.ID)
	gotAlbum, _, _ := s.store.getAlbum(record.ID)
	if gotAuthor.CurrentName != artist.CurrentName || gotAlbum.Title != record.Title {
		t.Fatal("an unapproved proposal changed the published catalog")
	}
	if err := runSQLiteStartupRepairs(context.Background(), s.store.db); err != nil {
		t.Fatal(err)
	}
	reviewer := mustCreateCatalogTestUser(t, s.store, "metadata-review@example.com")
	lease, err := s.store.acquireCatalogReviewLease(reviewer.ID, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	authorID := mcpID(authorUpdate, "submissionId")
	albumID := mcpID(albumUpdate, "submissionId")
	pending, err := s.store.listCatalogReviewSubmissions(reviewer.ID, owner.ID, lease.LeaseToken)
	if err != nil || len(pending) != 2 {
		t.Fatalf("review queue = %v, %v", pending, err)
	}
	if _, err := s.store.approveCatalogSubmission(reviewer.ID, authorID, lease.LeaseToken); err != nil {
		t.Fatal(err)
	}
	gotAuthor, _, _ = s.store.getAuthor(artist.ID)
	if gotAuthor.CurrentName != "Proposed name" {
		t.Fatalf("published author = %v", gotAuthor)
	}
	// A manual edit after submission must survive approval of a rebased patch.
	if _, _, err := s.store.updateAlbum(record.ID, upsertAlbumRequest{
		Title: record.Title, ReleaseDate: record.ReleaseDate, IsPublished: record.IsPublished, CoverImagePath: "/api/album-covers/new.png",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.approveCatalogSubmission(reviewer.ID, albumID, lease.LeaseToken); !errors.Is(err, errCatalogSubmissionDependency) {
		t.Fatalf("stale album proposal = %v", err)
	}
	feedback, err := s.store.requestCatalogSubmissionChanges(reviewer.ID, albumID, lease.LeaseToken, catalogReviewDecisionRequest{Message: "Rebase against the latest cover"})
	if err != nil {
		t.Fatal(err)
	}
	corrected := callMCP(t, s, "update_album_update_submission", map[string]any{
		"requestId": "album-correction", "submissionId": albumID, "expectedRevision": feedback.Revision,
		"refreshBaseline": true, "title": "Corrected title",
	})
	callMCP(t, s, "resubmit_submission", map[string]any{
		"requestId": "album-resubmission", "submissionId": albumID, "expectedRevision": mcpID(corrected, "revision"),
	})
	if _, err := s.store.approveCatalogSubmission(reviewer.ID, albumID, lease.LeaseToken); err != nil {
		t.Fatal(err)
	}
	gotAlbum, _, _ = s.store.getAlbum(record.ID)
	if gotAlbum.Title != "Corrected title" || gotAlbum.CoverImagePath != "/api/album-covers/new.png" || !reflect.DeepEqual(gotAlbum.TrackIDs, record.TrackIDs) {
		t.Fatalf("rebased album = %v", gotAlbum)
	}
}

func TestMCPPublishedUpdatesAutoApprove(t *testing.T) {
	s, owner := newMCPTestService(t)
	grantMCPUpdateAutoApproval(t, s, owner.ID)
	record, _, artist := trackNumberFixture(t, s.store)
	photo := uploadMCP(t, s, "author_photo", "new-photo", "photo.png", catalogTestPNG(t, 2, 2))
	cover := uploadMCP(t, s, "album_cover", "new-cover", "cover.png", catalogTestPNG(t, 2, 2))
	audio := trackUpdateTestAudio(t, s, "approved-replacement")
	updates := []struct {
		tool string
		args map[string]any
	}{
		{"submit_author_update", map[string]any{"requestId": "author-update", "authorId": artist.ID, "currentName": "Updated artist", "photoUploadTokens": []any{photo["uploadToken"]}}},
		{"submit_album_update", map[string]any{"requestId": "album-update", "albumId": record.ID, "title": "Updated album", "coverUploadToken": cover["uploadToken"]}},
		{"submit_track_update", map[string]any{"requestId": "track-update", "trackId": record.TrackIDs[0], "name": "Updated track", "audioUploadToken": audio}},
	}
	for _, update := range updates {
		result := callMCP(t, s, update.tool, update.args)
		if result["status"] != catalogSubmissionStatusApproved || result["decidedAt"] == nil ||
			result["decidedByUserId"] != nil || result["entity"].(map[string]any)["isOutdated"] != false {
			t.Fatalf("%s decision = %v", update.tool, result)
		}
		if retry := callMCP(t, s, update.tool, update.args); !reflect.DeepEqual(result, retry) {
			t.Fatalf("%s retry changed the receipt", update.tool)
		}
	}
	gotAuthor, _, _ := s.store.getAuthor(artist.ID)
	gotAlbum, _, _ := s.store.getAlbum(record.ID)
	gotTrack, _, _ := s.store.get(record.TrackIDs[0])
	if gotAuthor.CurrentName != "Updated artist" || len(gotAuthor.Photos) != 1 || gotAlbum.Title != "Updated album" ||
		gotAlbum.CoverImagePath == "" || gotTrack.Name != "Updated track" {
		t.Fatalf("published author, album, track = %v, %v, %v", gotAuthor, gotAlbum, gotTrack)
	}
	name, ok := extractReferencedSongFileName(gotTrack.AudioFilePath)
	if !ok {
		t.Fatalf("published track audio = %q", gotTrack.AudioFilePath)
	}
	if _, err := os.Stat(filepath.Join(s.store.songsDir, name)); err != nil {
		t.Fatal(err)
	}
	staged, err := os.ReadDir(s.store.catalogSubmissionAudioDir())
	if err != nil || len(staged) != 0 {
		t.Fatalf("staged files = %v, %v", staged, err)
	}
	newAuthor := callMCP(t, s, "submit_author", map[string]any{"requestId": "new-artist", "currentName": "New artist"})
	if newAuthor["status"] != catalogSubmissionStatusPendingReview {
		t.Fatalf("auto-approval reached a new catalog submission: %v", newAuthor)
	}
}

func TestMCPAutoApprovalRollsBackPublishedAudioIfReceiptFails(t *testing.T) {
	s, owner := newMCPTestService(t)
	grantMCPUpdateAutoApproval(t, s, owner.ID)
	record, _, _ := trackNumberFixture(t, s.store)
	id := record.TrackIDs[0]
	token := trackUpdateTestAudio(t, s, "rollback-replacement")
	args := map[string]any{"requestId": "rollback-track", "trackId": id, "name": "Replacement", "audioUploadToken": token}
	before, _, _ := s.store.get(id)
	entries, err := os.ReadDir(s.store.songsDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`CREATE TRIGGER fail_mcp_receipt BEFORE INSERT ON mcp_requests
		BEGIN SELECT RAISE(ABORT, 'receipt unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if err := updateTestCall(s, "submit_track_update", args); err == nil {
		t.Fatal("expected receipt insertion failure")
	}
	after, _, _ := s.store.get(id)
	remaining, err := os.ReadDir(s.store.songsDir)
	if err != nil || len(entries) != len(remaining) || !reflect.DeepEqual(before, after) {
		t.Fatalf("failed transaction leaked catalog/audio writes: %v, %v", remaining, err)
	}
	if _, err := s.store.db.Exec("DROP TRIGGER fail_mcp_receipt"); err != nil {
		t.Fatal(err)
	}
	if retry := callMCP(t, s, "submit_track_update", args); retry["status"] != catalogSubmissionStatusApproved {
		t.Fatalf("retry = %v", retry)
	}
}

package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	permissionAccountDeletionManage = "account_deletion.manage"
	accountDeletionWindow           = 7 * 24 * time.Hour
	accountDeletionReceiptLifetime  = 30 * 24 * time.Hour
)

var errDeletionReviewRequired = errors.New("confirm that all published contributions have been resolved")
var errDeletionCatalogDependency = errors.New("resolve dependent catalog entries before completing deletion")

type accountDeletionStatus struct {
	RequestedAt time.Time  `json:"requestedAt"`
	DueAt       time.Time  `json:"dueAt"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
}

type accountDeletionItem struct {
	ID         int64          `json:"id"`
	EntityType string         `json:"entityType"`
	EntityID   int64          `json:"entityId"`
	Status     string         `json:"status"`
	Snapshot   map[string]any `json:"snapshot"`
}

type accountDeletionRequest struct {
	ID int64 `json:"id"`
	accountDeletionStatus
	Submissions []accountDeletionItem `json:"submissions"`
}

type accountDeletionFile struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type accountDeletionWork struct {
	userID         int64
	catalogCleaned bool
	files          []accountDeletionFile
}

type accountDeletionService struct {
	store           *trackStore
	agent           *agentGateway
	coversDirectory string
	photosDirectory string
}

func migrateAccountDeletion(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`ALTER TABLE users ADD COLUMN deletion_pending INTEGER NOT NULL DEFAULT 0 CHECK (deletion_pending IN (0, 1))`,
		`CREATE TABLE account_deletion_requests (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER UNIQUE,
			receipt_hash TEXT NOT NULL UNIQUE,
			requested_at TEXT NOT NULL,
			due_at TEXT NOT NULL,
			completed_at TEXT,
			catalog_cleaned INTEGER NOT NULL DEFAULT 0 CHECK (catalog_cleaned IN (0, 1)),
			files_json TEXT NOT NULL DEFAULT '[]'
		)`,
		`CREATE INDEX idx_account_deletions_pending ON account_deletion_requests (id) WHERE completed_at IS NULL`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	// These owner checks run in the same write transaction as the insert, including
	// requests which authenticated before account deletion committed.
	for _, owner := range []struct{ table, column string }{
		{"refresh_sessions", "user_id"},
		{"playlists", "user_id"},
		{"analytics_events", "user_id"},
		{"catalog_submissions", "requester_user_id"},
		{"catalog_submission_uploads", "requester_user_id"},
		{"catalog_review_leases", "requester_user_id"},
		{"catalog_review_leases", "reviewer_user_id"},
		{"user_roles", "user_id"},
	} {
		statement := fmt.Sprintf(`CREATE TRIGGER active_owner_%s_%s BEFORE INSERT ON %s
			WHEN NEW.%s IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM users WHERE id = NEW.%s AND deletion_pending = 0
			) BEGIN SELECT RAISE(IGNORE); END`, owner.table, owner.column, owner.table, owner.column, owner.column)
		if owner.table != "analytics_events" {
			statement = strings.Replace(statement, "RAISE(IGNORE)", "RAISE(ABORT, 'account is inactive')", 1)
		}
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO permissions (code, description, created_at) VALUES (?, ?, ?)`,
		permissionAccountDeletionManage, "Review and complete account deletion requests", formatSQLiteTime(time.Now().UTC())); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO role_permissions (role_id, permission_id)
		SELECT roles.id, permissions.id FROM roles CROSS JOIN permissions
		WHERE roles.name = 'admin' AND permissions.code = ?`, permissionAccountDeletionManage)
	return err
}

func validDeletionReceipt(receipt string) bool {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(receipt)
	return err == nil && len(decoded) == 32 && len(receipt) == base64.RawURLEncoding.EncodedLen(32)
}

func (service accountDeletionService) registerRoutes(mux *http.ServeMux, auth *authManager) {
	mux.Handle("POST /api/auth/account-deletion", requireAuth(auth, service.store, http.HandlerFunc(service.startHandler)))
	mux.HandleFunc("POST /api/auth/account-deletion/status", service.statusHandler)
	mux.Handle("GET /api/account-deletion-requests", requirePermission(auth, service.store, permissionAccountDeletionManage, http.HandlerFunc(service.listHandler)))
	mux.Handle("POST /api/account-deletion-requests/{id}/complete", requirePermission(auth, service.store, permissionAccountDeletionManage, http.HandlerFunc(service.completeHandler)))
}

func (service accountDeletionService) startHandler(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Password string `json:"password"`
		Receipt  string `json:"receipt"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeRequestDecodeError(w, err)
		return
	}
	if !validDeletionReceipt(request.Receipt) || request.Password == "" {
		http.Error(w, "password and a valid deletion receipt are required", http.StatusBadRequest)
		return
	}
	userID, _ := userIDFromContext(r.Context())
	item, needsReview, err := service.start(r.Context(), userID, request.Password, request.Receipt)
	switch {
	case errors.Is(err, errInvalidCredentials):
		http.Error(w, "invalid password", http.StatusForbidden)
		return
	case errors.Is(err, errLastAccessManager):
		http.Error(w, "another account must have access-control management permission before you can delete this account", http.StatusConflict)
		return
	case err != nil:
		writeSentryInternalError(w, r, err, "could not request account deletion", "account", "deletion.start")
		return
	}

	if !needsReview {
		completed, err := service.complete(r.Context(), item.ID, 0, false)
		if err == nil {
			item.accountDeletionStatus = completed
		} else {
			captureSentryError(r.Context(), err, "account", "deletion.cleanup")
		}
	}
	writeDeletionStatus(w, item.accountDeletionStatus)
}

func writeDeletionStatus(w http.ResponseWriter, status accountDeletionStatus) {
	w.Header().Set("Cache-Control", "no-store")
	code := http.StatusAccepted
	if status.CompletedAt != nil {
		code = http.StatusOK
	}
	writeJSON(w, code, status)
}

func (service accountDeletionService) statusHandler(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Receipt string `json:"receipt"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeRequestDecodeError(w, err)
		return
	}
	if !validDeletionReceipt(request.Receipt) {
		http.NotFound(w, r)
		return
	}
	status, err := service.store.deletionReceipt(r.Context(), request.Receipt)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeSentryInternalError(w, r, err, "could not read account deletion status", "account", "deletion.status")
		return
	}
	writeDeletionStatus(w, status)
}

func (service accountDeletionService) listHandler(w http.ResponseWriter, r *http.Request) {
	items, err := service.store.listDeletionRequests(r.Context())
	if err != nil {
		writeSentryInternalError(w, r, err, "could not list account deletion requests", "account", "deletion.list")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, items)
}

func (service accountDeletionService) completeHandler(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	var request struct {
		PublishedContributionsResolved bool `json:"publishedContributionsResolved"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeRequestDecodeError(w, err)
		return
	}
	managerID, _ := userIDFromContext(r.Context())
	status, err := service.complete(r.Context(), id, managerID, request.PublishedContributionsResolved)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case errors.Is(err, errInvalidCredentials):
		http.Error(w, "forbidden", http.StatusForbidden)
	case errors.Is(err, errDeletionReviewRequired), errors.Is(err, errDeletionCatalogDependency):
		http.Error(w, err.Error(), http.StatusConflict)
	case err != nil:
		writeSentryInternalError(w, r, err, "could not finish account deletion", "account", "deletion.complete")
	default:
		writeDeletionStatus(w, status)
	}
}

func (service accountDeletionService) start(ctx context.Context, userID int64, password, receipt string) (accountDeletionRequest, bool, error) {
	// Password verification is deliberately outside the SQLite transaction.
	user, found, err := service.store.userRepository.FindByID(ctx, userID)
	if err != nil {
		return accountDeletionRequest{}, false, err
	}
	if !found || !verifyPassword(password, user.PasswordHash) {
		return accountDeletionRequest{}, false, errInvalidCredentials
	}
	now := time.Now().UTC()
	item := accountDeletionRequest{accountDeletionStatus: accountDeletionStatus{RequestedAt: now, DueAt: now.Add(accountDeletionWindow)}}
	var needsReview bool
	err = service.store.unitOfWork.WithinTransaction(ctx, func(repositories domainRepositories) error {
		current, found, err := repositories.users.FindByID(ctx, userID)
		if err != nil {
			return err
		}
		if !found || current.PasswordHash != user.PasswordHash {
			return errInvalidCredentials
		}
		isManager, err := repositories.access.UserHasPermission(ctx, userID, permissionAccessControlManage)
		if err != nil {
			return err
		}
		adapter := repositories.deletions
		files, err := adapter.accountPlaylistCovers(ctx, userID)
		if err != nil {
			return err
		}
		if err := adapter.eraseAccountProfile(ctx, userID); err != nil {
			return err
		}
		if isManager {
			if err := ensureAccessManagerExists(ctx, repositories); err != nil {
				return err
			}
		}
		submissions, err := repositories.submissions.ListSubmissionsByRequester(ctx, userID)
		if err != nil {
			return err
		}
		needsReview = len(submissions) != 0
		media, err := json.Marshal(files)
		if err != nil {
			return err
		}
		return adapter.q.QueryRowContext(ctx, `INSERT INTO account_deletion_requests
			(user_id, receipt_hash, requested_at, due_at, files_json) VALUES (?, ?, ?, ?, ?) RETURNING id`,
			userID, hashToken(receipt), formatSQLiteTime(item.RequestedAt), formatSQLiteTime(item.DueAt), string(media)).Scan(&item.ID)
	})
	return item, needsReview, err
}

func (repository *sqliteRepositories) eraseAccountProfile(ctx context.Context, userID int64) error {
	statements := []string{
		`UPDATE users SET deletion_pending = 1, email = 'deleted-account:' || id, password_hash = '' WHERE id = ?`,
		`DELETE FROM refresh_sessions WHERE user_id = ?`,
		`DELETE FROM playlists WHERE user_id = ?`,
		`DELETE FROM analytics_events WHERE user_id = ?`,
		`DELETE FROM privacy_policy_acceptances WHERE user_id = ?`,
		`DELETE FROM user_roles WHERE user_id = ?`,
		`UPDATE user_roles SET assigned_by_user_id = NULL WHERE assigned_by_user_id = ?`,
		`DELETE FROM access_control_audit_events WHERE actor_user_id = ?1 OR target_user_id = ?1`,
		`DELETE FROM catalog_review_leases WHERE requester_user_id = ?1 OR reviewer_user_id = ?1`,
		`DELETE FROM catalog_submission_feedback WHERE reviewer_user_id = ?`,
		`UPDATE catalog_submissions SET decided_by_user_id = NULL WHERE decided_by_user_id = ?`,
		`DELETE FROM import_rating_events WHERE user_id = ?1 OR actor_user_id = ?1`,
		`UPDATE mcp_settings SET acting_user_id = NULL, version = version + 1 WHERE acting_user_id = ?`,
		`DELETE FROM mcp_requests WHERE user_id = ?`,
	}
	for _, statement := range statements {
		if _, err := repository.q.ExecContext(ctx, statement, userID); err != nil {
			return translateSQLiteError(err)
		}
	}
	_, err := repository.q.ExecContext(ctx, `DELETE FROM account_deletion_requests WHERE completed_at <= ?`,
		formatSQLiteTime(time.Now().UTC().Add(-accountDeletionReceiptLifetime)))
	return translateSQLiteError(err)
}

func scanDeletionStatus(requested, due string, completed sql.NullString) (accountDeletionStatus, error) {
	var result accountDeletionStatus
	var err error
	if result.RequestedAt, err = parseSQLiteTime(requested); err != nil {
		return result, err
	}
	if result.DueAt, err = parseSQLiteTime(due); err != nil {
		return result, err
	}
	if completed.Valid {
		value, err := parseSQLiteTime(completed.String)
		if err != nil {
			return result, err
		}
		result.CompletedAt = &value
	}
	return result, nil
}

func (s *trackStore) deletionReceipt(ctx context.Context, receipt string) (accountDeletionStatus, error) {
	var requested, due string
	var completed sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT requested_at, due_at, completed_at
		FROM account_deletion_requests WHERE receipt_hash = ? AND (completed_at IS NULL OR completed_at > ?)`,
		hashToken(receipt), formatSQLiteTime(time.Now().UTC().Add(-accountDeletionReceiptLifetime))).Scan(&requested, &due, &completed)
	if err != nil {
		return accountDeletionStatus{}, err
	}
	return scanDeletionStatus(requested, due, completed)
}

func (s *trackStore) listDeletionRequests(ctx context.Context) ([]accountDeletionRequest, error) {
	result := []accountDeletionRequest{}
	err := s.unitOfWork.WithinReadTransaction(ctx, func(repositories domainRepositories) error {
		items, users, err := repositories.deletions.pendingAccountDeletions(ctx)
		if err != nil {
			return err
		}
		for index, item := range items {
			submissions, err := repositories.submissions.ListSubmissionsByRequester(ctx, users[index])
			if err != nil {
				return err
			}
			item.Submissions = make([]accountDeletionItem, 0, len(submissions))
			for _, submission := range submissions {
				item.Submissions = append(item.Submissions, accountDeletionItem{
					ID: submission.ID, EntityType: submission.EntityType, EntityID: submission.EntityID,
					Status: submission.Status, Snapshot: submission.Snapshot,
				})
			}
			result = append(result, item)
		}
		return nil
	})
	return result, err
}

func (repository *sqliteRepositories) pendingAccountDeletions(ctx context.Context) (items []accountDeletionRequest, users []int64, returnErr error) {
	rows, err := repository.q.QueryContext(ctx, `SELECT id, user_id, requested_at, due_at
		FROM account_deletion_requests WHERE completed_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, nil, err
	}
	defer joinRowsCloseError(&returnErr, rows, "list deletion requests")
	for rows.Next() {
		var item accountDeletionRequest
		var userID int64
		var requested, due string
		if err := rows.Scan(&item.ID, &userID, &requested, &due); err != nil {
			return nil, nil, err
		}
		item.accountDeletionStatus, err = scanDeletionStatus(requested, due, sql.NullString{})
		if err != nil {
			return nil, nil, err
		}
		items, users = append(items, item), append(users, userID)
	}
	return items, users, rows.Err()
}

func (service accountDeletionService) complete(ctx context.Context, requestID, managerID int64, publishedResolved bool) (accountDeletionStatus, error) {
	var work accountDeletionWork
	var status accountDeletionStatus
	err := service.store.unitOfWork.WithinTransaction(ctx, func(repositories domainRepositories) error {
		if managerID != 0 {
			allowed, err := repositories.access.UserHasPermission(ctx, managerID, permissionAccountDeletionManage)
			if err != nil {
				return err
			}
			if !allowed {
				return errInvalidCredentials
			}
		}
		adapter := repositories.deletions
		var requested, due, filesJSON string
		var completed sql.NullString
		var userID sql.NullInt64
		if err := adapter.q.QueryRowContext(ctx, `SELECT user_id, requested_at, due_at, completed_at, catalog_cleaned, files_json
			FROM account_deletion_requests WHERE id = ?`, requestID).Scan(&userID, &requested, &due, &completed, &work.catalogCleaned, &filesJSON); err != nil {
			return err
		}
		var err error
		status, err = scanDeletionStatus(requested, due, completed)
		if err != nil || completed.Valid {
			return err
		}
		work.userID = userID.Int64
		if err := json.Unmarshal([]byte(filesJSON), &work.files); err != nil {
			return err
		}
		if work.catalogCleaned {
			return nil
		}
		catalogFiles, err := cleanupAccountCatalog(ctx, repositories, work.userID, publishedResolved)
		if err != nil {
			return err
		}
		work.files = append(work.files, catalogFiles...)
		data, err := json.Marshal(work.files)
		if err != nil {
			return err
		}
		_, err = adapter.q.ExecContext(ctx, `UPDATE account_deletion_requests SET catalog_cleaned = 1, files_json = ? WHERE id = ?`, string(data), requestID)
		return err
	})
	if err != nil || status.CompletedAt != nil {
		return status, err
	}
	for _, file := range work.files {
		if err := service.removeFile(ctx, file); err != nil {
			return status, err
		}
	}
	if service.agent != nil {
		if err := service.agent.deleteAccountData(ctx, work.userID); err != nil {
			return status, err
		}
	}
	completed := time.Now().UTC()
	var storedCompletion string
	err = service.store.db.QueryRowContext(ctx, `UPDATE account_deletion_requests SET completed_at = COALESCE(completed_at, ?),
		user_id = NULL, files_json = '[]' WHERE id = ? RETURNING completed_at`,
		formatSQLiteTime(completed), requestID).Scan(&storedCompletion)
	if err == nil {
		completed, err = parseSQLiteTime(storedCompletion)
		status.CompletedAt = &completed
	}
	return status, err
}

func cleanupAccountCatalog(ctx context.Context, repositories domainRepositories, userID int64, publishedResolved bool) ([]accountDeletionFile, error) {
	submissions, err := repositories.submissions.ListSubmissionsByRequester(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, submission := range submissions {
		if submission.Status == catalogSubmissionStatusApproved && !publishedResolved {
			return nil, errDeletionReviewRequired
		}
	}
	files, err := repositories.deletions.accountUploadFiles(ctx, userID)
	if err != nil {
		return nil, err
	}
	for _, submission := range submissions {
		files = append(files, submissionMedia(submission)...)
	}
	for _, file := range files {
		if file.Kind == "song" {
			used, err := repositories.deletions.accountSongReferenced(ctx, file.Name)
			if err != nil {
				return nil, err
			}
			if used {
				return nil, errDeletionCatalogDependency
			}
		}
	}
	// Tracks must go first so their albums and artists can be removed safely.
	for _, entityType := range []string{catalogSubmissionEntityTrack, catalogSubmissionEntityAlbum, catalogSubmissionEntityAuthor} {
		for _, submission := range submissions {
			if submission.EntityType != entityType || submission.Status == catalogSubmissionStatusApproved || submission.Status == catalogSubmissionStatusCancelled {
				continue
			}
			_, err := deleteCatalogSubmissionEntity(ctx, repositories, entityType, submission.EntityID)
			if errors.Is(err, errCatalogSubmissionDependency) {
				return nil, errDeletionCatalogDependency
			}
			if err != nil && !errors.Is(err, errCatalogSubmissionNotFound) {
				return nil, err
			}
		}
	}
	for _, statement := range []string{
		`DELETE FROM mcp_uploads WHERE user_id = ?`,
		`UPDATE mcp_uploads SET claimed_submission_id = NULL WHERE claimed_submission_id IN (SELECT id FROM catalog_submissions WHERE requester_user_id = ?)`,
		`DELETE FROM catalog_submission_uploads WHERE requester_user_id = ?`,
		`DELETE FROM catalog_submissions WHERE requester_user_id = ?`,
	} {
		if _, err := repositories.deletions.q.ExecContext(ctx, statement, userID); err != nil {
			return nil, translateSQLiteError(err)
		}
	}
	if err := repositories.users.Delete(ctx, userID); err != nil {
		return nil, err
	}
	slices.SortFunc(files, func(left, right accountDeletionFile) int {
		if order := strings.Compare(left.Kind, right.Kind); order != 0 {
			return order
		}
		return strings.Compare(left.Name, right.Name)
	})
	return slices.Compact(files), nil
}

func (repository *sqliteRepositories) accountUploadFiles(ctx context.Context, userID int64) (files []accountDeletionFile, returnErr error) {
	rows, err := repository.q.QueryContext(ctx, `SELECT 'staged_audio', stored_file_name FROM catalog_submission_uploads WHERE requester_user_id = ?1
		UNION SELECT CASE kind WHEN 'author_photo' THEN 'author' WHEN 'album_cover' THEN 'cover' ELSE 'staged_audio' END, stored_name
		FROM mcp_uploads WHERE user_id = ?1`, userID)
	if err != nil {
		return nil, err
	}
	defer joinRowsCloseError(&returnErr, rows, "list deletion uploads")
	for rows.Next() {
		var file accountDeletionFile
		if err := rows.Scan(&file.Kind, &file.Name); err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

func (repository *sqliteRepositories) accountPlaylistCovers(ctx context.Context, userID int64) (files []accountDeletionFile, returnErr error) {
	rows, err := repository.q.QueryContext(ctx, `SELECT DISTINCT cover_image_path FROM playlists WHERE user_id = ? AND cover_image_path != ''`, userID)
	if err != nil {
		return nil, err
	}
	defer joinRowsCloseError(&returnErr, rows, "list deletion playlist covers")
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		if file, ok := accountFileFromPath(path, "/api/album-covers/", "cover"); ok {
			files = append(files, file)
		}
	}
	return files, rows.Err()
}

func accountFileFromPath(path, prefix, kind string) (accountDeletionFile, bool) {
	if !strings.HasPrefix(path, prefix) {
		return accountDeletionFile{}, false
	}
	name, err := url.PathUnescape(strings.TrimPrefix(path, prefix))
	return accountDeletionFile{Kind: kind, Name: name}, err == nil && validDeletionFileName(name)
}

func submissionMedia(submission catalogSubmission) []accountDeletionFile {
	var files []accountDeletionFile
	add := func(value any, prefix, kind string) {
		path, _ := value.(string)
		if file, ok := accountFileFromPath(path, prefix, kind); ok {
			files = append(files, file)
		}
	}
	switch submission.EntityType {
	case catalogSubmissionEntityTrack:
		if submission.Status == catalogSubmissionStatusApproved {
			add(submission.Snapshot["audioFilePath"], "/api/songs/", "song")
		}
	case catalogSubmissionEntityTrackUpdate:
		before, _ := submission.Snapshot["before"].(map[string]any)
		after, _ := submission.Snapshot["after"].(map[string]any)
		oldPath, _ := before["audioFilePath"].(string)
		newPath, _ := after["audioFilePath"].(string)
		if submission.Status == catalogSubmissionStatusApproved && oldPath != newPath {
			add(newPath, "/api/songs/", "song")
		}
	case catalogSubmissionEntityAlbum:
		add(submission.Snapshot["coverImagePath"], "/api/album-covers/", "cover")
	case catalogSubmissionEntityAuthor:
		photos, _ := submission.Snapshot["photos"].([]any)
		for _, photo := range photos {
			add(photo, "/api/author-photos/", "author")
		}
	}
	return files
}

func validDeletionFileName(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !strings.ContainsAny(name, "/\\\x00")
}

const accountSongReferenceQuery = `SELECT EXISTS (SELECT 1 FROM tracks WHERE audio_file_path = ? OR audio_file_path = ?)`

func (repository *sqliteRepositories) accountSongReferenced(ctx context.Context, name string) (bool, error) {
	var used bool
	err := repository.q.QueryRowContext(ctx, accountSongReferenceQuery,
		"/api/songs/"+name, "/api/songs/"+url.PathEscape(name)).Scan(&used)
	return used, err
}

func (service accountDeletionService) removeFile(ctx context.Context, file accountDeletionFile) error {
	if !validDeletionFileName(file.Name) {
		return errors.New("invalid stored media filename in deletion request")
	}
	var directory, prefix, referenceQuery string
	switch file.Kind {
	case "staged_audio":
		directory = service.store.catalogSubmissionAudioDir()
		referenceQuery = `SELECT EXISTS (SELECT 1 FROM catalog_submission_uploads WHERE stored_file_name = ? OR stored_file_name = ?)`
	case "song":
		directory, prefix = service.store.songsDir, "/api/songs/"
		referenceQuery = accountSongReferenceQuery
	case "cover":
		directory, prefix = service.coversDirectory, "/api/album-covers/"
		referenceQuery = `SELECT EXISTS (SELECT 1 FROM albums WHERE cover_image_path IN (?1, ?2)
			UNION ALL SELECT 1 FROM playlists WHERE cover_image_path IN (?1, ?2))`
	case "author":
		directory, prefix = service.photosDirectory, "/api/author-photos/"
		referenceQuery = `SELECT EXISTS (SELECT 1 FROM authors JOIN json_each(photos_json) WHERE json_each.value IN (?1, ?2))`
	default:
		return errors.New("unknown stored media kind in deletion request")
	}
	if directory == "" {
		return errors.New("media directory for account deletion is not configured")
	}
	// Serialize the final reference check with catalog writes.
	return service.store.unitOfWork.WithinTransaction(ctx, func(repositories domainRepositories) error {
		var used bool
		err := repositories.deletions.q.QueryRowContext(ctx, referenceQuery, prefix+file.Name, prefix+url.PathEscape(file.Name)).Scan(&used)
		if err != nil || used {
			return err
		}
		return removeFileForCleanup(filepath.Join(directory, file.Name))
	})
}

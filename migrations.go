package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"
)

type schemaMigration struct {
	version int
	name    string
	apply   func(context.Context, *sql.Tx) error
}

func defaultSchemaMigrations() []schemaMigration {
	return []schemaMigration{
		{version: 1, name: "initial application schema", apply: createInitialSchema},
		{version: 2, name: "track creation timestamps", apply: migrateTrackCreatedAt},
		{version: 3, name: "unique system playlists", apply: migrateUniqueSystemPlaylists},
		{version: 4, name: "repository query indexes", apply: migrateRepositoryIndexes},
		{version: 5, name: "normalized system playlist keys", apply: migrateUniqueSystemPlaylists},
		{version: 6, name: "role based access control", apply: migrateRoleBasedAccessControl},
		{version: 7, name: "catalog submission approval workflow", apply: migrateCatalogSubmissionWorkflow},
		{version: 8, name: "retain rejected catalog dependencies", apply: migrateRejectedCatalogDependencies},
		{version: 9, name: "MCP submission integration", apply: migrateMCP},
		{version: 10, name: "album ordering revisions and permission", apply: migrateTrackNumber},
		{version: 11, name: "reviewed album track order proposals", apply: migrateAlbumTrackOrderSubmissions},
		{version: 12, name: "persistent album track numbers", apply: migratePersistentTrackNumbers},
		{version: 13, name: "reviewed track lyrics proposals", apply: migrateTrackLyricsSubmissions},
		{version: 14, name: "reviewed published track updates", apply: migrateTrackUpdateSubmissions},
		{version: 15, name: "agent conversation access", apply: migrateAgentPermission},
		{version: 16, name: "account deletion requests", apply: migrateAccountDeletion},
		{version: 17, name: "reviewed catalog metadata updates and MCP auto-approval", apply: migrateCatalogMetadataUpdates},
		{version: 18, name: "MCP catalog submission auto-approval description", apply: migrateCatalogAutoApprovalDescription},
		{version: 19, name: "server privacy policies and listener acceptance", apply: migratePrivacyPolicies},
		{version: 20, name: "versioned track genre analyses", apply: migrateTrackGenres},
		{version: 21, name: "track lyrics applicability", apply: migrateTrackLyricsApplicability},
	}
}

func migrateTrackLyricsApplicability(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`ALTER TABLE tracks ADD COLUMN is_lyrics_applicable INTEGER NOT NULL DEFAULT 1 CHECK (is_lyrics_applicable IN (0, 1))`,
		`CREATE TRIGGER tracks_require_lyrics_applicability
		 BEFORE UPDATE OF is_lyrics_applicable ON tracks
		 WHEN NEW.is_lyrics_applicable = 0 AND EXISTS (SELECT 1 FROM lyrics WHERE track_id = NEW.id)
		 BEGIN SELECT RAISE(ABORT, 'lyrics require isLyricsApplicable=true'); END`,
		`CREATE TRIGGER lyrics_require_applicable_track_insert
		 BEFORE INSERT ON lyrics
		 WHEN EXISTS (SELECT 1 FROM tracks WHERE id = NEW.track_id AND is_lyrics_applicable = 0)
		 BEGIN SELECT RAISE(ABORT, 'lyrics require isLyricsApplicable=true'); END`,
		`CREATE TRIGGER lyrics_require_applicable_track_update
		 BEFORE UPDATE ON lyrics
		 WHEN EXISTS (SELECT 1 FROM tracks WHERE id = NEW.track_id AND is_lyrics_applicable = 0)
		 BEGIN SELECT RAISE(ABORT, 'lyrics require isLyricsApplicable=true'); END`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func migrateRejectedCatalogDependencies(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE authors_new (
			id INTEGER PRIMARY KEY, current_name TEXT NOT NULL, photos_json TEXT NOT NULL,
			publication_status TEXT NOT NULL DEFAULT 'published'
				CHECK (publication_status IN ('published', 'pending_review', 'changes_requested', 'rejected')),
			requested_by_user_id INTEGER REFERENCES users(id) ON DELETE RESTRICT
		)`,
		`INSERT INTO authors_new SELECT id, current_name, photos_json, publication_status, requested_by_user_id FROM authors`,
		`DROP TABLE authors`,
		`ALTER TABLE authors_new RENAME TO authors`,
		`CREATE INDEX idx_authors_publication ON authors (publication_status, requested_by_user_id, id)`,
		`CREATE TABLE albums_new (
			id INTEGER PRIMARY KEY, title TEXT NOT NULL, cover_image_path TEXT NOT NULL,
			author_ids_json TEXT NOT NULL, release_date TEXT NOT NULL, is_published INTEGER NOT NULL,
			track_ids_json TEXT NOT NULL, additional_info_json TEXT NOT NULL,
			publication_status TEXT NOT NULL DEFAULT 'published'
				CHECK (publication_status IN ('published', 'pending_review', 'changes_requested', 'rejected')),
			requested_by_user_id INTEGER REFERENCES users(id) ON DELETE RESTRICT
		)`,
		`INSERT INTO albums_new SELECT id, title, cover_image_path, author_ids_json, release_date, is_published,
			track_ids_json, additional_info_json, publication_status, requested_by_user_id FROM albums`,
		`DROP TABLE albums`,
		`ALTER TABLE albums_new RENAME TO albums`,
		`CREATE INDEX idx_albums_publication ON albums (publication_status, requested_by_user_id, id)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func runSQLiteMigrations(ctx context.Context, db *sql.DB, migrations []schemaMigration) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema migrations table: %w", err)
	}

	ordered := append([]schemaMigration(nil), migrations...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].version < ordered[j].version })
	lastVersion := 0
	for _, migration := range ordered {
		if migration.version <= 0 || migration.version <= lastVersion {
			return fmt.Errorf("schema migrations must have unique, increasing positive versions: %d", migration.version)
		}
		lastVersion = migration.version

		var applied int
		err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, migration.version).Scan(&applied)
		if err != nil {
			return fmt.Errorf("check schema migration %d: %w", migration.version, err)
		}
		if applied != 0 {
			continue
		}

		log.Printf("applying SQLite schema migration %d (%s)", migration.version, migration.name)
		if err := applySQLiteMigration(ctx, db, migration); err != nil {
			return err
		}
		log.Printf("applied SQLite schema migration %d (%s)", migration.version, migration.name)
	}
	return nil
}

func applySQLiteMigration(ctx context.Context, db *sql.DB, migration schemaMigration) (returnErr error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin schema migration %d: %w", migration.version, err)
	}
	committed := false
	defer func() {
		if !committed {
			joinRollbackError(&returnErr, tx, fmt.Sprintf("schema migration %d", migration.version))
		}
	}()

	if err := migration.apply(ctx, tx); err != nil {
		return fmt.Errorf("apply schema migration %d (%s): %w", migration.version, migration.name, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
		migration.version, migration.name, formatSQLiteTime(time.Now().UTC())); err != nil {
		return fmt.Errorf("record schema migration %d: %w", migration.version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit schema migration %d: %w", migration.version, err)
	}
	committed = true
	return nil
}

func createInitialSchema(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS store_metadata (key TEXT PRIMARY KEY, value INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS authors (id INTEGER PRIMARY KEY, current_name TEXT NOT NULL, photos_json TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS albums (
			id INTEGER PRIMARY KEY,
			title TEXT NOT NULL,
			cover_image_path TEXT NOT NULL,
			author_ids_json TEXT NOT NULL,
			release_date TEXT NOT NULL,
			is_published INTEGER NOT NULL,
			track_ids_json TEXT NOT NULL,
			additional_info_json TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS tracks (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			author_ids_json TEXT NOT NULL,
			album_id INTEGER NOT NULL,
			audio_file_path TEXT NOT NULL,
			additional_info_json TEXT NOT NULL,
			source_metadata_json TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS users (
			id INTEGER PRIMARY KEY,
			email TEXT NOT NULL UNIQUE,
			role TEXT NOT NULL,
			password_hash TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS refresh_sessions (
			id TEXT PRIMARY KEY,
			user_id INTEGER NOT NULL,
			token_hash TEXT NOT NULL,
			created_at TEXT NOT NULL,
			expires_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS playlists (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL,
			name TEXT NOT NULL,
			description TEXT NOT NULL,
			cover_image_path TEXT NOT NULL,
			visibility TEXT NOT NULL,
			share_token TEXT NOT NULL,
			track_items_json TEXT NOT NULL,
			system INTEGER NOT NULL,
			kind TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS lyrics (
			id INTEGER PRIMARY KEY,
			track_id INTEGER NOT NULL UNIQUE,
			type TEXT NOT NULL,
			plain_text TEXT,
			language_code TEXT,
			source TEXT,
			is_verified INTEGER NOT NULL,
			updated_at TEXT NOT NULL,
			created_at TEXT NOT NULL,
			lines_json TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS analytics_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id TEXT NOT NULL UNIQUE,
			user_id INTEGER,
			client_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			event_type TEXT NOT NULL,
			track_id INTEGER,
			playlist_id INTEGER,
			album_id INTEGER,
			position_ms INTEGER,
			duration_ms INTEGER,
			search_query TEXT,
			metadata_json TEXT NOT NULL,
			client_time TEXT NOT NULL,
			received_at TEXT NOT NULL,
			platform TEXT NOT NULL,
			app_version TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS author_popularity_snapshot (
			author_id INTEGER PRIMARY KEY,
			ranking_position INTEGER NOT NULL UNIQUE,
			listened_ms INTEGER NOT NULL,
			calculated_at TEXT NOT NULL,
			window_started_at TEXT NOT NULL,
			window_ended_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_events_user_received ON analytics_events (user_id, received_at)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_events_client_received ON analytics_events (client_id, received_at)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_events_type_received ON analytics_events (event_type, received_at)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_events_track_received ON analytics_events (track_id, received_at)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_events_client_session_time ON analytics_events (client_id, session_id, client_time, id)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_events_client_time ON analytics_events (client_time)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func migrateTrackCreatedAt(ctx context.Context, tx *sql.Tx) (returnErr error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(tracks)`)
	if err != nil {
		return err
	}
	hasCreatedAt := false
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull int
		var defaultValue any
		var pk int
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if name == "created_at" {
			hasCreatedAt = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if hasCreatedAt {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE tracks ADD COLUMN created_at TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}

	idRows, err := tx.QueryContext(ctx, `SELECT id FROM tracks ORDER BY id DESC`)
	if err != nil {
		return err
	}
	var ids []int64
	for idRows.Next() {
		var id int64
		if err := idRows.Scan(&id); err != nil {
			_ = idRows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := idRows.Err(); err != nil {
		_ = idRows.Close()
		return err
	}
	if err := idRows.Close(); err != nil {
		return err
	}
	baseTime := time.Now().UTC().Truncate(time.Second)
	for index, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE tracks SET created_at = ? WHERE id = ?`,
			formatSQLiteTime(baseTime.Add(-time.Duration(index)*time.Second)), id); err != nil {
			return err
		}
	}
	return nil
}

func migrateUniqueSystemPlaylists(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, user_id, track_items_json,
		CASE WHEN system = 1 AND TRIM(kind) = '' THEN 'favorites' ELSE LOWER(TRIM(kind)) END
		FROM playlists
		WHERE LOWER(TRIM(kind)) IN ('favorites', 'dislikes') OR (system = 1 AND TRIM(kind) = '')
		ORDER BY user_id, kind, id`)
	if err != nil {
		return err
	}
	type systemPlaylistRow struct {
		id, userID int64
		kind       string
		items      []playlistTrack
	}
	var items []systemPlaylistRow
	for rows.Next() {
		var item systemPlaylistRow
		var trackItemsJSON string
		if err := rows.Scan(&item.id, &item.userID, &trackItemsJSON, &item.kind); err != nil {
			_ = rows.Close()
			return err
		}
		if err := unmarshalJSONColumn(trackItemsJSON, &item.items); err != nil {
			_ = rows.Close()
			return err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	canonical := make(map[string]systemPlaylistRow)
	for _, item := range items {
		key := fmt.Sprintf("%d\x00%s", item.userID, item.kind)
		first, exists := canonical[key]
		if !exists {
			canonical[key] = item
			continue
		}
		for _, trackItem := range item.items {
			first.items = appendPlaylistTrack(first.items, trackItem)
		}
		encoded, err := marshalJSONColumn(first.items)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE playlists SET track_items_json = ? WHERE id = ?`, encoded, first.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM playlists WHERE id = ?`, item.id); err != nil {
			return err
		}
		canonical[key] = first
	}
	for _, item := range canonical {
		if _, err := tx.ExecContext(ctx, `UPDATE playlists SET system = 1, kind = ? WHERE id = ?`, item.kind, item.id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_playlists_user_system_kind
		ON playlists (user_id, kind) WHERE kind IN ('favorites', 'dislikes')`)
	return err
}

func migrateRepositoryIndexes(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`CREATE INDEX IF NOT EXISTS idx_refresh_sessions_token_hash ON refresh_sessions (token_hash)`,
		`CREATE INDEX IF NOT EXISTS idx_refresh_sessions_expires_at ON refresh_sessions (expires_at)`,
		`CREATE INDEX IF NOT EXISTS idx_tracks_album_id ON tracks (album_id)`,
		`CREATE INDEX IF NOT EXISTS idx_playlists_user_id ON playlists (user_id, id)`,
		`CREATE INDEX IF NOT EXISTS idx_lyrics_track_id ON lyrics (track_id)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func migrateRoleBasedAccessControl(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE roles (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			description TEXT NOT NULL,
			system INTEGER NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE permissions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			code TEXT NOT NULL UNIQUE,
			description TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE user_roles (
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			role_id INTEGER NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
			assigned_at TEXT NOT NULL,
			assigned_by_user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
			PRIMARY KEY (user_id, role_id)
		)`,
		`CREATE TABLE role_permissions (
			role_id INTEGER NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
			permission_id INTEGER NOT NULL REFERENCES permissions(id) ON DELETE CASCADE,
			PRIMARY KEY (role_id, permission_id)
		)`,
		`CREATE TABLE access_control_audit_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			actor_user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
			action TEXT NOT NULL,
			target_user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
			target_role_id INTEGER REFERENCES roles(id) ON DELETE SET NULL,
			target_permission_id INTEGER REFERENCES permissions(id) ON DELETE SET NULL,
			details_json TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE INDEX idx_user_roles_role_id ON user_roles (role_id, user_id)`,
		`CREATE INDEX idx_role_permissions_permission_id ON role_permissions (permission_id, role_id)`,
		`CREATE INDEX idx_access_control_audit_created_at ON access_control_audit_events (created_at DESC, id DESC)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}

	now := formatSQLiteTime(time.Now().UTC())
	for _, role := range defaultRBACRoles() {
		if _, err := tx.ExecContext(ctx, `INSERT INTO roles (name, description, system, created_at) VALUES (?, ?, 1, ?)`, role.Name, role.Description, now); err != nil {
			return err
		}
	}
	for _, permission := range definedPermissions() {
		if _, err := tx.ExecContext(ctx, `INSERT INTO permissions (code, description, created_at) VALUES (?, ?, ?)`, permission.Code, permission.Description, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO role_permissions (role_id, permission_id)
		SELECT roles.id, permissions.id FROM roles CROSS JOIN permissions WHERE roles.name = ?`, roleAdmin); err != nil {
		return err
	}
	for _, code := range defaultListenerPermissionCodes() {
		if _, err := tx.ExecContext(ctx, `INSERT INTO role_permissions (role_id, permission_id)
			SELECT roles.id, permissions.id FROM roles, permissions WHERE roles.name = ? AND permissions.code = ?`, roleListener, code); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_roles (user_id, role_id, assigned_at, assigned_by_user_id)
		SELECT users.id, roles.id, ?, NULL
		FROM users
		JOIN roles ON roles.name = CASE WHEN LOWER(TRIM(users.role)) = ? THEN ? ELSE ? END`, now, roleAdmin, roleAdmin, roleListener); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO user_roles (user_id, role_id, assigned_at, assigned_by_user_id)
		SELECT (SELECT MIN(id) FROM users), roles.id, ?, NULL
		FROM roles
		WHERE roles.name = ?
			AND EXISTS (SELECT 1 FROM users)
			AND NOT EXISTS (
				SELECT 1 FROM user_roles JOIN roles assigned_role ON assigned_role.id = user_roles.role_id
				WHERE assigned_role.name = ?
			)`, now, roleAdmin, roleAdmin); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE users DROP COLUMN role`); err != nil {
		return err
	}
	return nil
}

func migrateCatalogSubmissionWorkflow(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`ALTER TABLE authors ADD COLUMN publication_status TEXT NOT NULL DEFAULT 'published'
			CHECK (publication_status IN ('published', 'pending_review', 'changes_requested'))`,
		`ALTER TABLE authors ADD COLUMN requested_by_user_id INTEGER REFERENCES users(id) ON DELETE RESTRICT`,
		`ALTER TABLE albums ADD COLUMN publication_status TEXT NOT NULL DEFAULT 'published'
			CHECK (publication_status IN ('published', 'pending_review', 'changes_requested'))`,
		`ALTER TABLE albums ADD COLUMN requested_by_user_id INTEGER REFERENCES users(id) ON DELETE RESTRICT`,
		`ALTER TABLE tracks ADD COLUMN publication_status TEXT NOT NULL DEFAULT 'published'
			CHECK (publication_status IN ('published', 'pending_review', 'changes_requested'))`,
		`ALTER TABLE tracks ADD COLUMN requested_by_user_id INTEGER REFERENCES users(id) ON DELETE RESTRICT`,
		`CREATE TABLE catalog_submissions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			entity_type TEXT NOT NULL CHECK (entity_type IN ('author', 'album', 'track')),
			entity_id INTEGER NOT NULL,
			requester_user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
			status TEXT NOT NULL CHECK (status IN ('pending_review', 'changes_requested', 'approved', 'rejected', 'cancelled')),
			snapshot_json TEXT NOT NULL,
			created_at TEXT NOT NULL,
			submitted_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			decided_at TEXT,
			decided_by_user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
			UNIQUE (entity_type, entity_id)
		)`,
		`CREATE TABLE catalog_submission_feedback (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			submission_id INTEGER NOT NULL REFERENCES catalog_submissions(id) ON DELETE CASCADE,
			reviewer_user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
			kind TEXT NOT NULL CHECK (kind IN ('changes_requested', 'rejected')),
			message TEXT NOT NULL,
			rating_penalty INTEGER NOT NULL DEFAULT 0 CHECK (rating_penalty >= 0),
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE import_rating_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			submission_id INTEGER REFERENCES catalog_submissions(id) ON DELETE SET NULL,
			actor_user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
			event_key TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL CHECK (kind IN ('track_approved', 'lyrics_bonus', 'review_penalty')),
			delta INTEGER NOT NULL,
			reason TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE catalog_review_leases (
			requester_user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
			reviewer_user_id INTEGER NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
			lease_token TEXT NOT NULL UNIQUE,
			acquired_at TEXT NOT NULL,
			heartbeat_at TEXT NOT NULL,
			expires_at TEXT NOT NULL
		)`,
		`CREATE TABLE catalog_submission_uploads (
			token TEXT PRIMARY KEY,
			requester_user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			stored_file_name TEXT NOT NULL UNIQUE,
			original_file_name TEXT NOT NULL,
			created_at TEXT NOT NULL,
			claimed_track_id INTEGER UNIQUE REFERENCES tracks(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX idx_authors_publication ON authors (publication_status, requested_by_user_id, id)`,
		`CREATE INDEX idx_albums_publication ON albums (publication_status, requested_by_user_id, id)`,
		`CREATE INDEX idx_tracks_publication ON tracks (publication_status, requested_by_user_id, id)`,
		`CREATE INDEX idx_catalog_submissions_requester_status ON catalog_submissions (requester_user_id, status, submitted_at, id)`,
		`CREATE INDEX idx_catalog_submissions_review_queue ON catalog_submissions (status, requester_user_id, submitted_at, id)`,
		`CREATE INDEX idx_catalog_submission_feedback_submission ON catalog_submission_feedback (submission_id, created_at, id)`,
		`CREATE INDEX idx_import_rating_events_user ON import_rating_events (user_id, created_at, id)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}

	now := formatSQLiteTime(time.Now().UTC())
	for _, definition := range definedPermissions() {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO permissions (code, description, created_at) VALUES (?, ?, ?)`,
			definition.Code, definition.Description, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO role_permissions (role_id, permission_id)
		SELECT roles.id, permissions.id FROM roles CROSS JOIN permissions WHERE roles.name = ?`, roleAdmin); err != nil {
		return err
	}
	for _, code := range defaultListenerPermissionCodes() {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO role_permissions (role_id, permission_id)
			SELECT roles.id, permissions.id FROM roles, permissions WHERE roles.name = ? AND permissions.code = ?`, roleListener, code); err != nil {
			return err
		}
	}
	return nil
}

func runSQLiteStartupRepairs(ctx context.Context, db *sql.DB) (returnErr error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin SQLite startup repairs: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			joinRollbackError(&returnErr, tx, "SQLite startup repairs")
		}
	}()

	if err := validateSQLiteRelationships(ctx, tx); err != nil {
		return err
	}

	counters := []struct {
		key   string
		query string
	}{
		{"next_track_id", `SELECT COALESCE(MAX(id), 0) + 1 FROM tracks`},
		{"next_album_id", `SELECT COALESCE(MAX(id), 0) + 1 FROM albums`},
		{"next_author_id", `SELECT COALESCE(MAX(id), 0) + 1 FROM authors`},
		{"next_user_id", `SELECT COALESCE(MAX(id), 0) + 1 FROM users`},
		{"next_playlist_id", `SELECT COALESCE(MAX(id), 0) + 1 FROM playlists`},
		{"next_lyrics_id", `SELECT COALESCE(MAX(id), 0) + 1 FROM lyrics`},
		{"next_lyrics_line_id", `SELECT COALESCE(MAX(CAST(json_extract(lines.value, '$.id') AS INTEGER)), 0) + 1 FROM lyrics LEFT JOIN json_each(lyrics.lines_json) AS lines`},
	}
	for _, counter := range counters {
		var minimum int64
		if err := tx.QueryRowContext(ctx, counter.query).Scan(&minimum); err != nil {
			return fmt.Errorf("calculate %s: %w", counter.key, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO store_metadata (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = MAX(store_metadata.value, excluded.value)`, counter.key, minimum); err != nil {
			return fmt.Errorf("repair %s: %w", counter.key, err)
		}
	}

	repositories := newDomainRepositories(tx)
	rows, err := tx.QueryContext(ctx, `SELECT users.id, kinds.kind
		FROM users CROSS JOIN (SELECT 'favorites' AS kind UNION ALL SELECT 'dislikes') AS kinds
		WHERE users.deletion_pending = 0 AND NOT EXISTS (
			SELECT 1 FROM playlists
			WHERE playlists.user_id = users.id AND playlists.kind = kinds.kind
		)
		ORDER BY users.id, kinds.kind`)
	if err != nil {
		return fmt.Errorf("find missing system playlists: %w", err)
	}
	type missingSystemPlaylist struct {
		userID int64
		kind   string
	}
	var missing []missingSystemPlaylist
	for rows.Next() {
		var item missingSystemPlaylist
		if err := rows.Scan(&item.userID, &item.kind); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan missing system playlist: %w", err)
		}
		missing = append(missing, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate missing system playlists: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close missing system playlists: %w", err)
	}
	for _, item := range missing {
		id, err := repositories.metadata.AllocateID(ctx, "next_playlist_id")
		if err != nil {
			return err
		}
		name := "Favorites"
		if item.kind == playlistKindDislikes {
			name = "Disliked"
		}
		if err := repositories.playlists.Insert(ctx, playlist{
			ID: id, UserID: item.userID, Name: name, Visibility: playlistVisibilityPrivate,
			TrackItems: []playlistTrack{}, System: true, Kind: item.kind,
		}); err != nil {
			return fmt.Errorf("create missing %s playlist for user %d: %w", item.kind, item.userID, err)
		}
	}
	if err := repositories.sessions.DeleteExpired(ctx, time.Now().UTC()); err != nil {
		return fmt.Errorf("remove expired refresh sessions: %w", err)
	}
	var foreignKeyViolation string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT "table" || ':' || rowid FROM pragma_foreign_key_check LIMIT 1), '')`).Scan(&foreignKeyViolation); err != nil {
		return fmt.Errorf("check SQLite relationships: %w", err)
	}
	if foreignKeyViolation != "" {
		return fmt.Errorf("invalid SQLite relationship at %s", foreignKeyViolation)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit SQLite startup repairs: %w", err)
	}
	committed = true
	return nil
}

func validateSQLiteRelationships(ctx context.Context, tx *sql.Tx) error {
	checks := []struct {
		domain string
		query  string
	}{
		{"authors", `SELECT id FROM authors WHERE id <= 0 OR TRIM(current_name) = '' OR json_valid(photos_json) = 0 OR (publication_status = 'published') != (requested_by_user_id IS NULL) ORDER BY id LIMIT 1`},
		{"albums", `SELECT id FROM albums WHERE id <= 0 OR TRIM(title) = '' OR TRIM(release_date) = '' OR json_valid(author_ids_json) = 0 OR json_valid(additional_info_json) = 0 OR (publication_status = 'published') != (requested_by_user_id IS NULL) ORDER BY id LIMIT 1`},
		{"tracks", `SELECT id FROM tracks WHERE id <= 0 OR TRIM(name) = '' OR TRIM(audio_file_path) = '' OR TRIM(created_at) = '' OR json_valid(author_ids_json) = 0 OR json_valid(additional_info_json) = 0 OR json_valid(source_metadata_json) = 0 OR track_number <= 0 OR (publication_status = 'published') != (requested_by_user_id IS NULL) ORDER BY id LIMIT 1`},
		{"users", `SELECT id FROM users WHERE id <= 0 OR TRIM(created_at) = '' OR
			(deletion_pending = 0 AND (TRIM(email) = '' OR TRIM(password_hash) = '')) OR
			(deletion_pending = 1 AND (email != 'deleted-account:' || id OR password_hash != '')) ORDER BY id LIMIT 1`},
		{"roles", `SELECT id FROM roles WHERE id <= 0 OR TRIM(name) = '' OR system NOT IN (0, 1) OR TRIM(created_at) = '' ORDER BY id LIMIT 1`},
		{"permissions", `SELECT id FROM permissions WHERE id <= 0 OR TRIM(code) = '' OR TRIM(created_at) = '' ORDER BY id LIMIT 1`},
		{"roles", `SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM roles WHERE name = 'admin' AND system = 1) OR NOT EXISTS (SELECT 1 FROM roles WHERE name = 'listener' AND system = 1)`},
		{"refresh_sessions", `SELECT rowid FROM refresh_sessions WHERE TRIM(id) = '' OR TRIM(token_hash) = '' OR TRIM(created_at) = '' OR TRIM(expires_at) = '' ORDER BY rowid LIMIT 1`},
		{"playlists", `SELECT id FROM playlists WHERE id <= 0 OR TRIM(name) = '' OR json_valid(track_items_json) = 0 ORDER BY id LIMIT 1`},
		{"lyrics", `SELECT id FROM lyrics WHERE id <= 0 OR TRIM(type) = '' OR TRIM(updated_at) = '' OR TRIM(created_at) = '' OR json_valid(lines_json) = 0 ORDER BY id LIMIT 1`},
		{"tracks", `SELECT tracks.id FROM tracks LEFT JOIN albums ON albums.id = tracks.album_id WHERE albums.id IS NULL ORDER BY tracks.id LIMIT 1`},
		{"tracks", `SELECT tracks.id FROM tracks WHERE json_array_length(tracks.author_ids_json) = 0 OR EXISTS (SELECT 1 FROM json_each(tracks.author_ids_json) AS item LEFT JOIN authors ON authors.id = CAST(item.value AS INTEGER) WHERE authors.id IS NULL) ORDER BY tracks.id LIMIT 1`},
		{"refresh_sessions", `SELECT refresh_sessions.rowid FROM refresh_sessions LEFT JOIN users ON users.id = refresh_sessions.user_id WHERE users.id IS NULL ORDER BY refresh_sessions.rowid LIMIT 1`},
		{"playlists", `SELECT playlists.id FROM playlists LEFT JOIN users ON users.id = playlists.user_id WHERE users.id IS NULL ORDER BY playlists.id LIMIT 1`},
		{"lyrics", `SELECT lyrics.id FROM lyrics LEFT JOIN tracks ON tracks.id = lyrics.track_id WHERE tracks.id IS NULL ORDER BY lyrics.id LIMIT 1`},
		{"catalog_submissions", `SELECT id FROM catalog_submissions WHERE id <= 0 OR entity_id <= 0 OR requester_user_id <= 0 OR json_valid(snapshot_json) = 0 OR TRIM(created_at) = '' OR TRIM(submitted_at) = '' OR TRIM(updated_at) = '' ORDER BY id LIMIT 1`},
		{"catalog_submission_feedback", `SELECT id FROM catalog_submission_feedback WHERE id <= 0 OR TRIM(message) = '' OR rating_penalty < 0 OR TRIM(created_at) = '' ORDER BY id LIMIT 1`},
		{"catalog_review_leases", `SELECT requester_user_id FROM catalog_review_leases WHERE requester_user_id = reviewer_user_id OR TRIM(lease_token) = '' OR TRIM(acquired_at) = '' OR TRIM(heartbeat_at) = '' OR TRIM(expires_at) = '' ORDER BY requester_user_id LIMIT 1`},
		{"catalog_submission_uploads", `SELECT rowid FROM catalog_submission_uploads WHERE TRIM(token) = '' OR TRIM(stored_file_name) = '' OR TRIM(original_file_name) = '' OR TRIM(created_at) = '' ORDER BY rowid LIMIT 1`},
		{"catalog_submissions", `SELECT catalog_submissions.id FROM catalog_submissions
			WHERE status IN ('pending_review', 'changes_requested') AND NOT (
				(entity_type = 'author' AND EXISTS (SELECT 1 FROM authors WHERE authors.id = entity_id AND authors.requested_by_user_id = requester_user_id AND authors.publication_status = status)) OR
				(entity_type = 'album' AND EXISTS (SELECT 1 FROM albums WHERE albums.id = entity_id AND albums.requested_by_user_id = requester_user_id AND albums.publication_status = status)) OR
				(entity_type = 'track' AND EXISTS (SELECT 1 FROM tracks WHERE tracks.id = entity_id AND tracks.requested_by_user_id = requester_user_id AND tracks.publication_status = status)) OR
				(entity_type IN ('track_lyrics','track_update') AND CAST(json_extract(snapshot_json, '$.trackId') AS INTEGER) = entity_id) OR
				(entity_type IN ('author_update','album_update') AND CAST(json_extract(snapshot_json, '$.entityId') AS INTEGER) = entity_id) OR
				(entity_type = 'album_track_order' AND CAST(json_extract(snapshot_json, '$.albumId') AS INTEGER) = entity_id)
			) ORDER BY id LIMIT 1`},
		{"catalog_submissions", `SELECT catalog_submissions.id FROM catalog_submissions
			WHERE status = 'approved' AND (
				(entity_type = 'author' AND EXISTS (SELECT 1 FROM authors WHERE authors.id = entity_id AND (authors.publication_status != 'published' OR authors.requested_by_user_id IS NOT NULL))) OR
				(entity_type = 'album' AND EXISTS (SELECT 1 FROM albums WHERE albums.id = entity_id AND (albums.publication_status != 'published' OR albums.requested_by_user_id IS NOT NULL))) OR
				(entity_type = 'track' AND EXISTS (SELECT 1 FROM tracks WHERE tracks.id = entity_id AND (tracks.publication_status != 'published' OR tracks.requested_by_user_id IS NOT NULL)))
			) ORDER BY id LIMIT 1`},
		{"catalog_submissions", `SELECT catalog_submissions.id FROM catalog_submissions
			WHERE status = 'cancelled' AND (
				(entity_type = 'author' AND EXISTS (SELECT 1 FROM authors WHERE authors.id = entity_id)) OR
				(entity_type = 'album' AND EXISTS (SELECT 1 FROM albums WHERE albums.id = entity_id)) OR
				(entity_type = 'track' AND EXISTS (SELECT 1 FROM tracks WHERE tracks.id = entity_id))
			) ORDER BY id LIMIT 1`},
		{"catalog_submissions", `SELECT catalog_submissions.id FROM catalog_submissions
			WHERE status = 'rejected' AND (
				(entity_type = 'author' AND EXISTS (SELECT 1 FROM authors WHERE authors.id = entity_id AND (authors.publication_status != 'rejected' OR authors.requested_by_user_id != requester_user_id))) OR
				(entity_type = 'album' AND EXISTS (SELECT 1 FROM albums WHERE albums.id = entity_id AND (albums.publication_status != 'rejected' OR albums.requested_by_user_id != requester_user_id))) OR
				(entity_type = 'track' AND EXISTS (SELECT 1 FROM tracks WHERE tracks.id = entity_id))
			) ORDER BY id LIMIT 1`},
		{"authors", `SELECT authors.id FROM authors WHERE publication_status != 'published' AND NOT EXISTS (SELECT 1 FROM catalog_submissions WHERE entity_type = 'author' AND entity_id = authors.id) ORDER BY authors.id LIMIT 1`},
		{"albums", `SELECT albums.id FROM albums WHERE publication_status != 'published' AND NOT EXISTS (SELECT 1 FROM catalog_submissions WHERE entity_type = 'album' AND entity_id = albums.id) ORDER BY albums.id LIMIT 1`},
		{"tracks", `SELECT tracks.id FROM tracks WHERE publication_status != 'published' AND NOT EXISTS (SELECT 1 FROM catalog_submissions WHERE entity_type = 'track' AND entity_id = tracks.id) ORDER BY tracks.id LIMIT 1`},
	}
	for _, check := range checks {
		var id int64
		err := tx.QueryRowContext(ctx, check.query).Scan(&id)
		if err == nil {
			return fmt.Errorf("invalid SQLite %s row id %d", check.domain, id)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("validate SQLite %s: %w", check.domain, err)
		}
	}
	for _, definition := range definedPermissions() {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM permissions WHERE code = ?)`, definition.Code).Scan(&exists); err != nil {
			return fmt.Errorf("validate SQLite permission %s: %w", definition.Code, err)
		}
		if exists == 0 {
			return fmt.Errorf("missing SQLite permission %s", definition.Code)
		}
	}
	var usersExist, managersExist int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users), EXISTS (
		SELECT 1 FROM user_roles
		JOIN role_permissions ON role_permissions.role_id = user_roles.role_id
		JOIN permissions ON permissions.id = role_permissions.permission_id
		WHERE permissions.code = ?
	)`, permissionAccessControlManage).Scan(&usersExist, &managersExist); err != nil {
		return fmt.Errorf("validate SQLite access-control manager: %w", err)
	}
	if usersExist != 0 && managersExist == 0 {
		return errors.New("invalid SQLite access control: no user can manage access control")
	}
	return nil
}

func currentSchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return version, nil
}

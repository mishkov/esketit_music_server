package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

const listenerGenreLimit = 5

type trackGenre struct {
	Label string   `json:"label"`
	Score *float32 `json:"score,omitempty"`
}

type genreAudioTarget struct {
	trackAudioReference
	audioRevision int64
}

type trackGenreAnalysisKey struct {
	genreAudioTarget
	modelVersion string
	revision     string
}

func migrateTrackGenres(ctx context.Context, tx *sql.Tx) error {
	statements := []string{
		`ALTER TABLE tracks ADD COLUMN audio_revision INTEGER NOT NULL DEFAULT 1`,
		`CREATE TRIGGER tracks_genre_audio_revision
		AFTER UPDATE OF audio_file_path ON tracks
		WHEN OLD.audio_file_path <> NEW.audio_file_path
		BEGIN
			UPDATE tracks SET audio_revision = OLD.audio_revision + 1 WHERE id = NEW.id;
		END`,
		`CREATE TABLE genre_model_labels (
			model_version TEXT PRIMARY KEY,
			labels_json TEXT NOT NULL
		)`,
		`CREATE TABLE track_genre_analyses (
			track_id INTEGER PRIMARY KEY REFERENCES tracks(id) ON DELETE CASCADE,
			audio_revision INTEGER NOT NULL,
			model_version TEXT NOT NULL REFERENCES genre_model_labels(model_version),
			analysis_revision TEXT NOT NULL,
			analyzed_at TEXT NOT NULL,
			scores BLOB NOT NULL CHECK (length(scores) = 1600)
		)`,
		`CREATE TABLE track_genre_failures (
			track_id INTEGER PRIMARY KEY REFERENCES tracks(id) ON DELETE CASCADE,
			audio_revision INTEGER NOT NULL,
			model_version TEXT NOT NULL,
			analysis_revision TEXT NOT NULL,
			reason TEXT NOT NULL,
			retry_at INTEGER
		)`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func (r *sqliteRepositories) tracksDueForGenreAnalysis(ctx context.Context, model, revision string, now time.Time, limit int) ([]genreAudioTarget, error) {
	rows, err := r.q.QueryContext(ctx, `
		SELECT t.id, t.audio_file_path, t.audio_revision FROM tracks t
		WHERE t.publication_status = 'published' AND t.audio_file_path GLOB '/api/songs/*'
		  AND NOT EXISTS (
			SELECT 1 FROM track_genre_analyses a
			WHERE a.track_id = t.id AND a.audio_revision = t.audio_revision
			  AND a.model_version = ? AND a.analysis_revision = ?
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM track_genre_failures f
			WHERE f.track_id = t.id AND f.audio_revision = t.audio_revision
			  AND f.model_version = ? AND f.analysis_revision = ?
			  AND (f.retry_at IS NULL OR f.retry_at > ?)
		  )
		ORDER BY t.id LIMIT ?`, model, revision, model, revision, now.Unix(), limit)
	if err != nil {
		return nil, translateSQLiteError(err)
	}
	defer rows.Close()

	var items []genreAudioTarget
	for rows.Next() {
		var item genreAudioTarget
		if err := rows.Scan(&item.ID, &item.AudioFilePath, &item.audioRevision); err != nil {
			return nil, translateSQLiteError(err)
		}
		items = append(items, item)
	}
	return items, translateSQLiteError(rows.Err())
}

func encodeGenreScores(result detectorGenreResult) ([]byte, []byte, error) {
	slices.SortFunc(result.Genres, func(a, b detectorGenre) int { return strings.Compare(a.Label, b.Label) })
	labels := make([]string, len(result.Genres))
	scores := make([]byte, len(labels)*4)
	for i, genre := range result.Genres {
		if i > 0 && labels[i-1] == genre.Label {
			return nil, nil, errors.New("genre detector returned duplicate labels")
		}
		labels[i] = genre.Label
		binary.LittleEndian.PutUint32(scores[i*4:], math.Float32bits(float32(*genre.Score)))
	}
	labelJSON, err := json.Marshal(labels)
	return labelJSON, scores, err
}

// The INSERT and its track check run together so a completed request cannot
// attach scores to a track that changed audio or was deleted during inference.
func (r *sqliteRepositories) saveTrackGenreAnalysis(ctx context.Context, key trackGenreAnalysisKey, labels, scores []byte, now time.Time) error {
	if _, err := r.q.ExecContext(ctx, `INSERT INTO genre_model_labels (model_version, labels_json)
		VALUES (?, ?) ON CONFLICT (model_version) DO NOTHING`, key.modelVersion, string(labels)); err != nil {
		return translateSQLiteError(err)
	}
	var existing string
	if err := r.q.QueryRowContext(ctx, `SELECT labels_json FROM genre_model_labels WHERE model_version = ?`, key.modelVersion).Scan(&existing); err != nil {
		return translateSQLiteError(err)
	}
	if existing != string(labels) {
		return errors.New("genre detector changed labels without changing its model version")
	}

	result, err := r.q.ExecContext(ctx, `
		INSERT INTO track_genre_analyses (track_id, audio_revision, model_version, analysis_revision, analyzed_at, scores)
		SELECT id, audio_revision, ?, ?, ?, ? FROM tracks
		WHERE id = ? AND audio_revision = ? AND publication_status = 'published'
		ON CONFLICT (track_id) DO UPDATE SET audio_revision = excluded.audio_revision,
			model_version = excluded.model_version, analysis_revision = excluded.analysis_revision,
			analyzed_at = excluded.analyzed_at, scores = excluded.scores`,
		key.modelVersion, key.revision, formatSQLiteTime(now), scores, key.ID, key.audioRevision)
	if err != nil {
		return translateSQLiteError(err)
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	_, err = r.q.ExecContext(ctx, `DELETE FROM track_genre_failures WHERE track_id = ?`, key.ID)
	return translateSQLiteError(err)
}

func (r *sqliteRepositories) saveTrackGenreFailure(ctx context.Context, key trackGenreAnalysisKey, reason string, retryAt *time.Time) error {
	var nextAttempt any
	if retryAt != nil {
		nextAttempt = retryAt.Unix()
	}
	_, err := r.q.ExecContext(ctx, `
		INSERT INTO track_genre_failures (track_id, audio_revision, model_version, analysis_revision, reason, retry_at)
		SELECT id, audio_revision, ?, ?, ?, ? FROM tracks
		WHERE id = ? AND audio_revision = ? AND publication_status = 'published'
		ON CONFLICT (track_id) DO UPDATE SET audio_revision = excluded.audio_revision,
			model_version = excluded.model_version, analysis_revision = excluded.analysis_revision,
			reason = excluded.reason, retry_at = excluded.retry_at`,
		key.modelVersion, key.revision, reason, nextAttempt, key.ID, key.audioRevision)
	return translateSQLiteError(err)
}

type listenerGenreData struct {
	audioPath    string
	modelVersion string
	scores       []byte
	terminal     bool
}

func (r *sqliteRepositories) listenerGenreData(ctx context.Context, ids []int64, revision string) (map[int64]listenerGenreData, error) {
	// json_each keeps the bind count constant for large album or playlist responses.
	idJSON, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := r.q.QueryContext(ctx, `
		SELECT t.id, t.audio_file_path, COALESCE(a.model_version, ''), a.scores,
			(f.track_id IS NOT NULL AND f.retry_at IS NULL)
		FROM tracks t
		LEFT JOIN track_genre_analyses a ON a.track_id = t.id AND a.audio_revision = t.audio_revision
		LEFT JOIN track_genre_failures f ON f.track_id = t.id AND f.audio_revision = t.audio_revision
			AND f.analysis_revision = ?
		WHERE t.id IN (SELECT value FROM json_each(?)) AND t.publication_status = 'published'`, revision, string(idJSON))
	if err != nil {
		return nil, translateSQLiteError(err)
	}
	defer rows.Close()

	items := make(map[int64]listenerGenreData, len(ids))
	for rows.Next() {
		var id int64
		var item listenerGenreData
		if err := rows.Scan(&id, &item.audioPath, &item.modelVersion, &item.scores, &item.terminal); err != nil {
			return nil, translateSQLiteError(err)
		}
		items[id] = item
	}
	return items, translateSQLiteError(rows.Err())
}

func (r *sqliteRepositories) genreModelLabels(ctx context.Context, model string) ([]string, error) {
	var raw string
	if err := r.q.QueryRowContext(ctx, `SELECT labels_json FROM genre_model_labels WHERE model_version = ?`, model).Scan(&raw); err != nil {
		return nil, translateSQLiteError(err)
	}
	var labels []string
	if err := json.Unmarshal([]byte(raw), &labels); err != nil || len(labels) != genreLabelCount {
		return nil, errors.New("invalid stored genre model labels")
	}
	return labels, nil
}

func topTrackGenres(labels []string, scores []byte) ([]trackGenre, error) {
	if len(scores) != len(labels)*4 {
		return nil, errors.New("invalid stored genre score vector length")
	}
	ranked := make([]trackGenre, 0, listenerGenreLimit)
	for i, label := range labels {
		score := genreScoreAt(scores, i)
		if !(score >= 0 && score <= 1) {
			return nil, errors.New("invalid stored genre score")
		}
		rank := len(ranked)
		for rank > 0 && score > *ranked[rank-1].Score {
			rank--
		}
		if rank < listenerGenreLimit {
			if len(ranked) < listenerGenreLimit {
				ranked = append(ranked, trackGenre{})
			}
			copy(ranked[rank+1:], ranked[rank:])
			ranked[rank] = trackGenre{Label: label, Score: &score}
		}
	}
	return ranked, nil
}

func genreScoreAt(scores []byte, index int) float32 {
	return math.Float32frombits(binary.LittleEndian.Uint32(scores[index*4:]))
}

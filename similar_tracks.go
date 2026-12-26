package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
)

const similarTrackLimit = 30

type similarTrackResponse struct {
	trackResponse
	SimilarityScore float64 `json:"similarityScore"`
}

type genreTrackMatch struct {
	id    int64
	score float64
}

func similarTracksHandler(store *trackStore, auth *authManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseTrackID(strings.TrimSuffix(r.URL.Path, "/similar"))
		if err != nil {
			http.Error(w, "invalid track id", http.StatusBadRequest)
			return
		}

		items, found, err := store.getSimilarTrackResponses(r.Context(), id, optionalUserIDFromRequest(r, auth, store))
		if err != nil {
			writeSentryInternalError(w, r, err, "failed to get similar tracks", "database", "tracks.similar")
			return
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, items)
	}
}

func (s *trackStore) getSimilarTrackResponses(ctx context.Context, trackID, userID int64) ([]similarTrackResponse, bool, error) {
	result := make([]similarTrackResponse, 0)
	var found bool
	err := s.unitOfWork.WithinReadTransaction(ctx, func(repositories domainRepositories) error {
		source, ok, err := repositories.catalog.FindTrackByID(ctx, trackID)
		if err != nil || !ok || !catalogEntityVisible(source.PublicationStatus, source.RequestedByUserID, userID) {
			return err
		}
		found = true
		data, err := repositories.genres.listenerGenreData(ctx, []int64{trackID}, s.genreAnalysisRevision)
		if err != nil {
			return err
		}
		analysis := data[trackID]
		if len(analysis.scores) == 0 {
			return nil
		}

		matches, err := repositories.genres.rankTrackGenreMatches(ctx, trackID, analysis)
		if err != nil || len(matches) == 0 {
			return err
		}
		ids := make([]int64, len(matches))
		for i, match := range matches {
			ids[i] = match.id
		}
		tracks, err := repositories.reads.ListTracksByIDs(ctx, ids)
		if err != nil {
			return err
		}
		responses, err := s.buildTrackResponses(ctx, repositories, userID, tracks)
		if err != nil {
			return err
		}
		byID := make(map[int64]trackResponse, len(responses))
		for _, track := range responses {
			byID[track.ID] = track
		}
		for _, match := range matches {
			if track, ok := byID[match.id]; ok {
				result = append(result, similarTrackResponse{trackResponse: track, SimilarityScore: match.score})
			}
		}
		return nil
	})
	return result, found, err
}

func (r *sqliteRepositories) rankTrackGenreMatches(ctx context.Context, trackID int64, source listenerGenreData) ([]genreTrackMatch, error) {
	var reference [genreLabelCount]float64
	if len(source.scores) != len(reference)*4 {
		return nil, errors.New("invalid source genre score vector length")
	}
	var referenceSquaredNorm float64
	for i := range reference {
		score := genreScoreAt(source.scores, i)
		if !(score >= 0 && score <= 1) {
			return nil, errors.New("invalid source genre score")
		}
		reference[i] = float64(score)
		referenceSquaredNorm += reference[i] * reference[i]
	}
	if referenceSquaredNorm == 0 {
		return nil, nil
	}
	referenceNorm := math.Sqrt(referenceSquaredNorm)

	rows, err := r.q.QueryContext(ctx, `
		SELECT a.track_id, a.scores FROM track_genre_analyses a
		JOIN tracks t ON t.id = a.track_id AND t.audio_revision = a.audio_revision
		WHERE a.model_version = ? AND a.track_id <> ? AND t.publication_status = 'published'`,
		source.modelVersion, trackID)
	if err != nil {
		return nil, translateSQLiteError(err)
	}
	defer rows.Close()

	var matches []genreTrackMatch
	for rows.Next() {
		var id int64
		var candidate sql.RawBytes
		if err := rows.Scan(&id, &candidate); err != nil {
			return nil, translateSQLiteError(err)
		}
		if len(candidate) != len(reference)*4 {
			return nil, errors.New("invalid candidate genre score vector length")
		}
		var dot, squaredNorm float64
		for i, sourceScore := range reference {
			score := float64(genreScoreAt(candidate, i))
			if !(score >= 0 && score <= 1) {
				return nil, errors.New("invalid candidate genre score")
			}
			dot += sourceScore * score
			squaredNorm += score * score
		}
		if dot > 0 {
			score := min(1, dot/(referenceNorm*math.Sqrt(squaredNorm)))
			matches = append(matches, genreTrackMatch{id: id, score: score})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, translateSQLiteError(err)
	}
	slices.SortFunc(matches, func(a, b genreTrackMatch) int {
		if scoreOrder := cmp.Compare(b.score, a.score); scoreOrder != 0 {
			return scoreOrder
		}
		return cmp.Compare(a.id, b.id)
	})
	return matches[:min(len(matches), similarTrackLimit)], nil
}

package main

import "context"

func (s *trackStore) addListTrackGenres(ctx context.Context, repo *sqliteRepositories, items []trackResponse) {
	if len(items) == 0 {
		return
	}
	tracks := make([]*trackResponse, len(items))
	for i := range items {
		tracks[i] = &items[i]
	}
	s.addTrackGenres(ctx, repo, false, tracks...)
}

func (s *trackStore) addTrackGenres(ctx context.Context, repo *sqliteRepositories, detail bool, tracks ...*trackResponse) {
	if len(tracks) == 0 {
		return
	}
	ids := make([]int64, 0, len(tracks))
	for _, track := range tracks {
		if detail {
			track.GenreAnalysisStatus = "unavailable"
		}
		if track.IsAvailable {
			ids = append(ids, track.ID)
		}
	}
	data, err := repo.listenerGenreData(ctx, ids, s.genreAnalysisRevision)
	if err != nil {
		captureSentryError(ctx, err, "genre_analysis", "genre.read")
		return
	}

	labelsByModel := make(map[string][]string)
	for _, track := range tracks {
		item, ok := data[track.ID]
		if !track.IsAvailable || !ok {
			continue
		}
		if len(item.scores) == 0 {
			if _, local := genreAudioFileName(item.audioPath); detail && local && s.genreAnalysisRevision != "" && !item.terminal {
				track.GenreAnalysisStatus = "pending"
			}
			continue
		}

		labels, loaded := labelsByModel[item.modelVersion]
		if !loaded {
			labels, err = repo.genreModelLabels(ctx, item.modelVersion)
			labelsByModel[item.modelVersion] = labels
			if err != nil {
				captureSentryError(ctx, err, "genre_analysis", "genre.read_labels")
				continue
			}
		}
		if len(labels) == 0 {
			continue
		}
		genres, err := topTrackGenres(labels, item.scores)
		if err != nil {
			captureSentryError(ctx, err, "genre_analysis", "genre.read_scores")
			continue
		}
		track.Genres = genres
		if detail {
			track.GenreAnalysisStatus = "ready"
		}
	}
}

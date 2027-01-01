package main

import (
	"errors"
	"math"
)

// Accumulate every label by identity, not response rank. Do not mix different
// label sets even if all responses claim to use the same model version.
type genreScoreAggregate struct {
	model    string
	weighted map[string]float64
	duration float64
	segments int
}

func (a *genreScoreAggregate) add(result detectorGenreResult, duration float64) error {
	if !validGenreDuration(duration) || len(result.Genres) != genreLabelCount || !validGenreModelVersion(result.ModelVersion) {
		return errors.New("invalid genre segment result")
	}
	if a.segments == 0 {
		a.model = result.ModelVersion
		a.weighted = make(map[string]float64, genreLabelCount)
	} else if a.model != result.ModelVersion {
		return errors.New("genre detector changed model during segmented analysis")
	}
	seen := make(map[string]bool, genreLabelCount)
	for _, genre := range result.Genres {
		if seen[genre.Label] || genre.Score == nil || !(*genre.Score >= 0 && *genre.Score <= 1) {
			return errors.New("genre detector returned duplicate labels or invalid scores")
		}
		seen[genre.Label] = true
		if _, ok := a.weighted[genre.Label]; a.segments != 0 && !ok {
			return errors.New("genre detector changed labels during segmented analysis")
		}
	}
	for _, genre := range result.Genres {
		a.weighted[genre.Label] += *genre.Score * duration
	}
	a.duration += duration
	a.segments++
	return nil
}

func (a *genreScoreAggregate) result() (detectorGenreResult, error) {
	if a.segments != genreSegmentCount || !validGenreDuration(a.duration) {
		return detectorGenreResult{}, errors.New("incomplete segmented genre analysis")
	}
	result := detectorGenreResult{ModelVersion: a.model, Genres: make([]detectorGenre, 0, genreLabelCount)}
	for label, weighted := range a.weighted {
		// Clamp floating-point roundoff at the normalized score boundaries.
		score := math.Min(1, math.Max(0, weighted/a.duration))
		result.Genres = append(result.Genres, detectorGenre{Label: label, Score: &score})
	}
	return result, nil
}

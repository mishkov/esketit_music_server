package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestGenreLimitsConfiguration(t *testing.T) {
	t.Setenv("GENRE_SERVICE_URL", "http://detector:8080")
	t.Setenv("GENRE_SERVICE_TOKEN", "test-token")
	t.Setenv("GENRE_SCAN_INTERVAL", "")
	t.Setenv("GENRE_ANALYSIS_REVISION", "")
	t.Setenv("GENRE_MAX_INPUT_BYTES", "")
	t.Setenv("GENRE_MAX_AUDIO_SECONDS", "")
	t.Setenv("FFMPEG_BINARY", "")
	t.Setenv("FFPROBE_BINARY", "")
	a, err := loadGenreAnalysis(nil)
	if err != nil || a.limits != (genreAudioLimits{32 << 20, 600}) || a.revision != defaultGenreRevision {
		t.Fatalf("default configuration: %+v, %v", a, err)
	}
	if a.media != (ffmpegGenreAudio{"ffmpeg", "ffprobe"}) {
		t.Fatalf("default media tools: %+v", a.media)
	}
	t.Setenv("GENRE_MAX_INPUT_BYTES", "123456")
	t.Setenv("GENRE_MAX_AUDIO_SECONDS", "300")
	t.Setenv("FFPROBE_BINARY", "/custom/ffprobe")
	t.Setenv("FFMPEG_BINARY", "/custom/ffmpeg")
	a, err = loadGenreAnalysis(nil)
	if err != nil || a.limits != (genreAudioLimits{123456, 300}) || a.media != (ffmpegGenreAudio{"/custom/ffmpeg", "/custom/ffprobe"}) {
		t.Fatalf("custom configuration: %+v, %v", a, err)
	}
	for _, invalid := range []struct{ name, value string }{
		{"GENRE_MAX_INPUT_BYTES", "0"}, {"GENRE_MAX_INPUT_BYTES", "268435457"}, {"GENRE_MAX_INPUT_BYTES", "bad"},
		{"GENRE_MAX_AUDIO_SECONDS", "2"}, {"GENRE_MAX_AUDIO_SECONDS", "3601"}, {"GENRE_MAX_AUDIO_SECONDS", "NaN"},
	} {
		t.Run(invalid.name+invalid.value, func(t *testing.T) {
			t.Setenv(invalid.name, invalid.value)
			if _, err := loadGenreAnalysis(nil); err == nil {
				t.Fatal("accepted invalid detector limit")
			}
		})
	}
}

func TestGenreScoreAggregationValidatesEveryLabel(t *testing.T) {
	var one detectorGenreResult
	if err := json.Unmarshal([]byte(genreTestScores(t)), &one); err != nil {
		t.Fatal(err)
	}
	for _, variant := range []string{"duplicate", "changed label", "changed model", "missing", "invalid score", "zero duration"} {
		t.Run(variant, func(t *testing.T) {
			var acc genreScoreAggregate
			if err := acc.add(one, 10); err != nil {
				t.Fatal(err)
			}
			altered := detectorGenreResult{ModelVersion: one.ModelVersion, Genres: slices.Clone(one.Genres)}
			duration := 20.0
			switch variant {
			case "duplicate":
				altered.Genres[399] = altered.Genres[0]
			case "changed label":
				altered.Genres[0].Label = "another label"
			case "changed model":
				altered.ModelVersion = "new-model"
			case "missing":
				altered.Genres = altered.Genres[1:]
			case "invalid score":
				score := math.NaN()
				altered.Genres[0].Score = &score
			case "zero duration":
				duration = 0
			}
			if err := acc.add(altered, duration); err == nil {
				t.Fatal("invalid vector accepted")
			}
			if _, err := acc.result(); err == nil {
				t.Fatal("incomplete vector returned")
			}
		})
	}
}

func TestSegmentedGenreAnalysisAggregatesAllScoresAndCleansUp(t *testing.T) {
	for _, tc := range []struct {
		name       string
		duration   float64
		maxBytes   int64
		maxSeconds float64
		shrink     bool
	}{
		{"long", 2239, 32 << 20, 600, false},
		{"large", 100, 8, 600, true},
		{"both", 1000, 8, 300, true},
		{"higher detector limit still samples at most 600s", 2000, 32 << 20, 1200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestTrackStore(t)
			t.Cleanup(func() { _ = store.db.Close() })
			store.songsDir = t.TempDir()
			artist, release := seedPlaylistTrackDependencies(t, store)
			item := createGenreTestTrack(t, store, artist, release, 1, "original track audio")
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			var windows []genreAudioWindow
			var durations []float64
			var paths []string
			var result detectorGenreResult
			if err := json.Unmarshal([]byte(genreTestScores(t)), &result); err != nil {
				t.Fatal(err)
			}
			calls := 0
			analysis := newGenreTestAnalysis(t, store, func(audio string) (*http.Response, error) {
				if audio != strconv.Itoa(calls) {
					t.Fatalf("unexpected segment %q for request %d", audio, calls)
				}
				genres := slices.Clone(result.Genres)
				for i := range genres {
					score := float64(i+calls) / float64(genreLabelCount+genreSegmentCount)
					genres[i].Score = &score
				}
				if calls%2 == 1 {
					slices.Reverse(genres)
				}
				payload, err := json.Marshal(detectorGenreResult{ModelVersion: result.ModelVersion, Genres: genres})
				if err != nil {
					t.Fatal(err)
				}
				calls++
				return genreTestResponse(http.StatusOK, string(payload)), nil
			})
			analysis.limits = genreAudioLimits{tc.maxBytes, tc.maxSeconds}
			var lastDuration float64
			var shrunk [genreSegmentCount]bool
			analysis.media = genreTestMedia{
				probeFunc: func(_ context.Context, file *os.File) (genreAudioInfo, error) {
					if filepath.Base(file.Name()) != "segment" {
						return genreAudioInfo{duration: tc.duration, codec: "mp3"}, nil
					}
					durations = append(durations, lastDuration)
					return genreAudioInfo{duration: lastDuration, codec: "mp3"}, nil
				},
				extractFunc: func(_ context.Context, _ *os.File, _ genreAudioInfo, w genreAudioWindow, output string, maxBytes int64, _ bool) error {
					paths = append(paths, output)
					if tc.shrink && calls%2 == 0 && !shrunk[calls] {
						shrunk[calls] = true
						return os.WriteFile(output, make([]byte, maxBytes+1), 0o600)
					}
					windows = append(windows, w)
					lastDuration = w.duration
					return os.WriteFile(output, []byte(strconv.Itoa(calls)), 0o600)
				},
			}
			for i := 0; i < 2; i++ {
				if err := analysis.scan(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if calls != genreSegmentCount || len(windows) != genreSegmentCount {
				t.Fatalf("calls %d, windows %+v", calls, windows)
			}
			var total, weightedIndex float64
			for i, w := range windows {
				center := w.start + w.duration/2
				if math.Abs(center-tc.duration*(float64(i)+0.5)/5) > 1e-8 || w.start < 0 || w.start+w.duration > tc.duration {
					t.Fatalf("incorrect segment %d: %+v", i, w)
				}
				if durations[i] > tc.maxSeconds {
					t.Fatalf("overlong segment: %v", durations[i])
				}
				total += durations[i]
				weightedIndex += float64(i) * durations[i]
			}
			if total > min(tc.duration, tc.maxSeconds, float64(genreTotalSampleSeconds)) {
				t.Fatalf("total duration %f", total)
			}
			var scores []byte
			if err := store.db.QueryRow(`SELECT scores FROM track_genre_analyses WHERE track_id = ?`, item.ID).Scan(&scores); err != nil {
				t.Fatal(err)
			}
			if len(scores) != genreLabelCount*4 {
				t.Fatalf("incomplete score vector: %d bytes", len(scores))
			}
			for i := 0; i < genreLabelCount; i++ {
				want := float32((float64(i) + weightedIndex/total) / float64(genreLabelCount+genreSegmentCount))
				if got := genreScoreAt(scores, i); math.Abs(float64(got-want)) > 1e-7 {
					t.Fatalf("label %d: %v, want %v", i, got, want)
				}
			}
			assertGenreTemporaryFilesRemoved(t, temp, paths)
			original, err := os.ReadFile(filepath.Join(store.songsDir, item.Name+".mp3"))
			if err != nil || string(original) != item.Name {
				t.Fatalf("original modified: %q, %v", original, err)
			}
		})
	}
}

func assertGenreTemporaryFilesRemoved(t *testing.T, temp string, paths []string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("segment not removed: %s (%v)", p, err)
		}
	}
	entries, err := os.ReadDir(temp)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary directory not empty: %v, %v", entries, err)
	}
}

func TestSegmentedGenreAnalysisDiscardsPartialResults(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		status                          int
		cancelAt                        string
		expectFailure, retry, scanError bool
	}{
		{"terminal limit", 413, "", true, false, false},
		{"terminal decode", 422, "", true, false, false},
		{"track timeout", 504, "", true, true, false},
		{"service unavailable", 503, "", false, false, true},
		{"invalid response", 200, "", false, false, true},
		{"cancel upload", 0, "upload", false, false, true},
		{"cancel extraction", 0, "extract", false, false, true},
		{"audio revision changed", 0, "revision", false, false, false},
		{"extraction failure", 0, "failure", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestTrackStore(t)
			t.Cleanup(func() { _ = store.db.Close() })
			store.songsDir = t.TempDir()
			artist, release := seedPlaylistTrackDependencies(t, store)
			item := createGenreTestTrack(t, store, artist, release, 1, "partial")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			scores := genreTestScores(t)
			calls := 0
			analysis := newGenreTestAnalysis(t, store, func(_ string) (*http.Response, error) {
				calls++
				if calls == 2 {
					if tc.cancelAt == "upload" {
						cancel()
						return nil, ctx.Err()
					}
					if tc.cancelAt == "revision" {
						if _, err := store.db.Exec(`UPDATE tracks SET audio_revision = audio_revision+1 WHERE id = ?`, item.ID); err != nil {
							t.Fatal(err)
						}
					}
					if tc.status != 0 {
						return genreTestResponse(tc.status, `{"invalid":true}`), nil
					}
				}
				return genreTestResponse(http.StatusOK, scores), nil
			})
			var paths []string
			analysis.media = genreTestMedia{
				probeFunc: func(_ context.Context, f *os.File) (genreAudioInfo, error) {
					if filepath.Base(f.Name()) == "segment" {
						return genreAudioInfo{duration: 119.75, codec: "mp3"}, nil
					}
					return genreAudioInfo{duration: 1000, codec: "mp3"}, nil
				},
				extractFunc: func(ctx context.Context, _ *os.File, _ genreAudioInfo, _ genreAudioWindow, output string, _ int64, _ bool) error {
					paths = append(paths, output)
					if err := os.WriteFile(output, []byte("segment"), 0o600); err != nil {
						return err
					}
					if calls == 1 && tc.cancelAt == "extract" {
						cancel()
						return ctx.Err()
					}
					if calls == 1 && tc.cancelAt == "failure" {
						return errGenreInvalidMedia
					}
					return nil
				},
			}
			err := analysis.scan(ctx)
			if (err != nil) != tc.scanError {
				t.Fatalf("unexpected scan result: %v", err)
			}
			if (tc.cancelAt == "upload" || tc.cancelAt == "extract") && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation lost: %v", err)
			}
			var count int
			if err := store.db.QueryRow(`SELECT count(*) FROM track_genre_analyses WHERE track_id=?`, item.ID).Scan(&count); err != nil || count != 0 {
				t.Fatalf("partial persisted: %d, %v", count, err)
			}
			var retryCount int
			if err := store.db.QueryRow(`SELECT count(*), count(retry_at) FROM track_genre_failures WHERE track_id=?`, item.ID).Scan(&count, &retryCount); err != nil || (count == 1) != tc.expectFailure || (retryCount == 1) != tc.retry {
				t.Fatalf("failure/retry: %d/%d, %v", count, retryCount, err)
			}
			wantCalls := 2
			if tc.cancelAt == "extract" || tc.cancelAt == "failure" {
				wantCalls = 1
			}
			if tc.cancelAt == "revision" {
				wantCalls = 5
			}
			if calls != wantCalls {
				t.Fatalf("detector calls %d, want %d", calls, wantCalls)
			}
			assertGenreTemporaryFilesRemoved(t, temp, paths)
		})
	}
}

func genreFFmpegFixtureTools(t *testing.T) ffmpegGenreAudio {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("FFprobe unavailable")
	}
	return ffmpegGenreAudio{ffmpeg, ffprobe}
}

func generateGenreFixture(t *testing.T, media ffmpegGenreAudio, name, signal string, encoding ...string) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	args := append([]string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", signal}, encoding...)
	args = append(args, path)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, media.ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, output)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestGenreFFmpegProbesAndSegmentsSupportedAudio(t *testing.T) {
	media := genreFFmpegFixtureTools(t)
	for _, tc := range []struct {
		name     string
		encoding []string
		codec    string
	}{
		{"mp3", []string{"-c:a", "libmp3lame", "-b:a", "32k", "-f", "mp3"}, "mp3"},
		{"aac", []string{"-c:a", "aac", "-f", "adts"}, "aac"},
		{"m4a", []string{"-c:a", "aac", "-f", "ipod"}, "aac"},
		{"flac", []string{"-c:a", "flac", "-f", "flac"}, "flac"},
		{"wav24", []string{"-c:a", "pcm_s24le", "-f", "wav"}, "pcm_s24le"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Deliberately use a misleading extension. The detector and server
			// must both choose the format from the bytes.
			source := generateGenreFixture(t, media, "fixture.mp3", "sine=frequency=440:sample_rate=16000:duration=20", tc.encoding...)
			info, err := media.probe(context.Background(), source)
			if err != nil || math.Abs(info.duration-20) > 0.3 || info.codec != tc.codec {
				t.Fatalf("probe: %+v, %v", info, err)
			}
			a := genreAnalysis{limits: genreAudioLimits{32 << 20, 10}, media: media}
			output := filepath.Join(t.TempDir(), "segment")
			for i := 0; i < genreSegmentCount; i++ {
				segment, size, duration, err := a.prepareGenreSegment(context.Background(), source, info, output, i)
				if err != nil {
					t.Fatalf("segment %d: %v", i, err)
				}
				segment.Close()
				if size <= 0 || size > a.limits.maxBytes || duration <= 1.5 || duration > 2 {
					t.Fatalf("segment %d: duration %f, bytes %d", i, duration, size)
				}
				cmd := exec.Command(media.ffmpeg, "-v", "error", "-xerror", "-i", output, "-map", "0:a:0", "-f", "null", "-")
				if diagnostic, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("invalid prepared audio: %v: %s", err, diagnostic)
				}
			}
		})
	}
}

func TestGenreFFmpegShortensOversizedLosslessSegment(t *testing.T) {
	media := genreFFmpegFixtureTools(t)
	source := generateGenreFixture(t, media, "source.wav", "sine=frequency=440:sample_rate=16000:duration=20", "-c:a", "pcm_s24le")
	info, err := media.probe(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	a := genreAnalysis{limits: genreAudioLimits{32 << 10, 600}, media: media}
	segment, size, duration, err := a.prepareGenreSegment(context.Background(), source, info, filepath.Join(t.TempDir(), "segment"), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer segment.Close()
	if size <= 0 || size > a.limits.maxBytes || duration <= 0 || duration >= 4 {
		t.Fatalf("oversized file not shortened: %d bytes, %f seconds", size, duration)
	}
}

func TestGenreFFmpegDistributesActualAudioAcrossLongRecording(t *testing.T) {
	media := genreFFmpegFixtureTools(t)
	// Five different test-tone frequencies, one per equal part of a 610s
	// recording. Inspect the decoded samples to verify real seeking/distribution.
	source := generateGenreFixture(t, media, "long.mp3", "aevalsrc=sin(2*PI*(200+100*floor(t/122))*t):s=8000:d=610", "-c:a", "libmp3lame", "-b:a", "16k")
	info, err := media.probe(context.Background(), source)
	if err != nil || info.duration < 600 {
		t.Fatalf("long audio: %+v, %v", info, err)
	}
	a := genreAnalysis{limits: genreAudioLimits{32 << 20, 600}, media: media}
	output := filepath.Join(t.TempDir(), "segment")
	var total float64
	for i := 0; i < genreSegmentCount; i++ {
		segment, _, duration, err := a.prepareGenreSegment(context.Background(), source, info, output, i)
		if err != nil {
			t.Fatal(err)
		}
		segment.Close()
		total += duration
		// Compare spectral energy at the five test frequencies in a one-second
		// interval. Low bitrate MP3 can add spurious zero crossings.
		data, err := exec.Command(media.ffmpeg, "-v", "error", "-ss", "30", "-i", output, "-t", "1", "-f", "s16le", "-ac", "1", "-ar", "8000", "-").Output()
		if err != nil || len(data) != 16000 {
			t.Fatalf("decode sample: %d bytes, %v", len(data), err)
		}
		var strongest float64
		measured := 0
		for frequency := 200; frequency <= 600; frequency += 100 {
			var realPart, imagPart float64
			for j := 0; j < len(data); j += 2 {
				sample := float64(int16(uint16(data[j]) | uint16(data[j+1])<<8))
				angle := 2 * math.Pi * float64(frequency*(j/2)) / 8000
				realPart += sample * math.Cos(angle)
				imagPart += sample * math.Sin(angle)
			}
			if amplitude := math.Hypot(realPart, imagPart); amplitude > strongest {
				strongest, measured = amplitude, frequency
			}
		}
		want := 200 + i*100
		if measured != want {
			t.Fatalf("segment %d measured %d Hz, want %d Hz", i, measured, want)
		}
	}
	if total > 600 || total < 590 {
		t.Fatalf("combined sample duration = %.3f", total)
	}
}

func TestGenreFFmpegUploadsSmallTrackUnchanged(t *testing.T) {
	media := genreFFmpegFixtureTools(t)
	source := generateGenreFixture(t, media, "small.mp3", "sine=frequency=440:sample_rate=16000:duration=2", "-c:a", "libmp3lame")
	original, err := os.ReadFile(source.Name())
	if err != nil {
		t.Fatal(err)
	}
	store := newTestTrackStore(t)
	t.Cleanup(func() { _ = store.db.Close() })
	calls := 0
	a := newGenreTestAnalysis(t, store, func(audio string) (*http.Response, error) {
		calls++
		if audio != string(original) {
			t.Fatal("small track bytes were changed")
		}
		return genreTestResponse(http.StatusOK, genreTestScores(t)), nil
	})
	a.media = media
	result, err := a.detectTrackAudio(context.Background(), source, int64(len(original)), "discogs-test")
	if err != nil || calls != 1 || len(result.Genres) != genreLabelCount {
		t.Fatalf("small track: %d requests, %d scores, %v", calls, len(result.Genres), err)
	}
}

func TestGenreFFmpegRejectsUntrustedContent(t *testing.T) {
	media := genreFFmpegFixtureTools(t)
	for _, data := range []string{"not audio", "#EXTM3U\nhttps://example.invalid/audio.mp3\n", "ffconcat version 1.0\nfile /etc/passwd\n"} {
		t.Run(fmt.Sprintf("%q", data), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "untrusted.mp3")
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if _, err := media.probe(context.Background(), file); !errors.Is(err, errGenreInvalidMedia) {
				t.Fatalf("invalid media not rejected: %v", err)
			}
		})
	}
}

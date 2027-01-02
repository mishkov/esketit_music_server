package main

import (
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenreFFmpegRawVBRSeekWithAndWithoutPCMFallback(t *testing.T) {
	media := genreFFmpegFixtureTools(t)
	// No Xing seek table: bitrate estimates cannot be used to position the
	// extraction. Vary each region's frequency so the output is identifiable.
	source := generateGenreFixture(t, media, "unindexed.mp3", "aevalsrc=sin(2*PI*(200+100*floor(t/10))*t)/(1+floor(t/10)):s=16000:d=50",
		"-c:a", "libmp3lame", "-q:a", "4", "-write_xing", "0")
	ctx := context.Background()
	info, err := media.probe(ctx, source)
	if err != nil || math.Abs(info.duration-50) > 0.2 || !info.rawStream {
		t.Fatalf("VBR probe: %+v, %v", info, err)
	}
	output := filepath.Join(t.TempDir(), "segment")
	for _, fallback := range []bool{false, true} {
		for i := 0; i < genreSegmentCount; i++ {
			window := genreSegmentWindow(info.duration, 4, i)
			if err := media.extract(ctx, source, info, window, output, 32<<20, fallback); err != nil {
				t.Fatalf("extract region %d, PCM fallback %t: %v", i, fallback, err)
			}
			// Check a full second near the center, avoiding packet alignment and
			// MP3 reservoir artifacts at the start of a copied window.
			data, err := exec.Command(media.ffmpeg, "-v", "error", "-ss", "1", "-i", output, "-t", "1", "-f", "s16le", "-ac", "1", "-ar", "8000", "-").Output()
			if err != nil || len(data) != 16000 {
				t.Fatalf("decode VBR window: %d bytes, %v", len(data), err)
			}
			var strongest float64
			var measured int
			for frequency := 200; frequency <= 600; frequency += 100 {
				var realPart, imagPart float64
				for j := 0; j < len(data); j += 2 {
					sample := float64(int16(binary.LittleEndian.Uint16(data[j:])))
					angle := 2 * math.Pi * float64(frequency*(j/2)) / 8000
					realPart += sample * math.Cos(angle)
					imagPart += sample * math.Sin(angle)
				}
				if amplitude := math.Hypot(realPart, imagPart); amplitude > strongest {
					strongest, measured = amplitude, frequency
				}
			}
			if want := 200 + i*100; measured != want {
				t.Fatalf("region %d, PCM fallback %t: got %d Hz, want %d Hz", i, fallback, measured, want)
			}
		}
	}
}

func TestGenreFFmpegSizeOnlyAnalysisUploadsFiveBoundedSegments(t *testing.T) {
	media := genreFFmpegFixtureTools(t)
	source := generateGenreFixture(t, media, "source.wav", "sine=frequency=440:sample_rate=16000:duration=20", "-c:a", "pcm_s24le")
	original, err := os.ReadFile(source.Name())
	if err != nil {
		t.Fatal(err)
	}
	const maxBytes = 128 << 10
	if len(original) <= maxBytes {
		t.Fatal("fixture must exceed the configured byte limit")
	}
	store := newTestTrackStore(t)
	t.Cleanup(func() { _ = store.db.Close() })
	verifyFile := filepath.Join(t.TempDir(), "uploaded-segment")
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	calls := 0
	var total float64
	response := genreTestScores(t)
	a := newGenreTestAnalysis(t, store, func(audio string) (*http.Response, error) {
		if len(audio) == 0 || len(audio) > maxBytes {
			t.Fatalf("invalid upload size %d", len(audio))
		}
		if err := os.WriteFile(verifyFile, []byte(audio), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(verifyFile)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		duration, err := media.measureSegment(context.Background(), f, 4)
		if err != nil || duration <= 0 || duration > 4 {
			t.Fatalf("invalid uploaded audio duration %f: %v", duration, err)
		}
		total += duration
		calls++
		return genreTestResponse(http.StatusOK, response), nil
	})
	a.media = media
	a.limits = genreAudioLimits{maxBytes, 600}
	result, err := a.detectTrackAudio(context.Background(), source, int64(len(original)), "discogs-test")
	if err != nil || calls != genreSegmentCount || total > 20 || len(result.Genres) != genreLabelCount {
		t.Fatalf("size-only analysis: calls %d, duration %f, vector size %d, error %v", calls, total, len(result.Genres), err)
	}
	assertGenreTemporaryFilesRemoved(t, temp, nil)
	current, err := os.ReadFile(source.Name())
	if err != nil || string(current) != string(original) {
		t.Fatalf("stored source changed: %v", err)
	}
}

func TestGenreFFmpegEmbeddedArtwork(t *testing.T) {
	media := genreFFmpegFixtureTools(t)
	for _, format := range []string{"jpeg", "png"} {
		t.Run(format, func(t *testing.T) {
			cover := filepath.Join(t.TempDir(), "cover."+format)
			f, err := os.Create(cover)
			if err != nil {
				t.Fatal(err)
			}
			img := image.NewRGBA(image.Rect(0, 0, 64, 64))
			img.Set(0, 0, color.RGBA{R: 255, A: 255})
			if format == "jpeg" {
				err = jpeg.Encode(f, img, nil)
			} else {
				err = png.Encode(f, img)
			}
			if closeErr := f.Close(); err != nil || closeErr != nil {
				t.Fatalf("encode artwork: %v, close: %v", err, closeErr)
			}
			source := generateGenreFixture(t, media, "cover.mp3",
				"sine=frequency=440:sample_rate=16000:duration=20",
				"-i", cover, "-map", "0:a:0", "-map", "1:v:0",
				"-c:a", "libmp3lame", "-c:v", "copy", "-disposition:v", "attached_pic")
			original, err := os.ReadFile(source.Name())
			if err != nil {
				t.Fatal(err)
			}
			// Confirm that the fixture really contains both audio and artwork.
			streams, err := exec.Command(media.ffprobe, "-v", "error", "-show_entries",
				"stream=codec_type", "-of", "csv=p=0", source.Name()).Output()
			if err != nil || !strings.Contains(string(streams), "video") {
				t.Fatalf("fixture missing artwork: %s (%v)", streams, err)
			}
			info, err := media.probe(context.Background(), source)
			if err != nil || math.Abs(info.duration-20) > 0.3 || info.codec != "mp3" {
				t.Fatalf("probe with artwork: %+v, %v", info, err)
			}
			store := newTestTrackStore(t)
			t.Cleanup(func() { _ = store.db.Close() })
			scores := genreTestScores(t)
			calls := 0
			a := newGenreTestAnalysis(t, store, func(audio string) (*http.Response, error) {
				calls++
				if audio != string(original) {
					t.Fatal("ordinary track with artwork must be uploaded unchanged")
				}
				return genreTestResponse(http.StatusOK, scores), nil
			})
			a.media = media
			if _, err := a.detectTrackAudio(context.Background(), source, int64(len(original)), "discogs-test"); err != nil || calls != 1 {
				t.Fatalf("full track with artwork: %d calls, %v", calls, err)
			}

			calls = 0
			verify := filepath.Join(t.TempDir(), "segment")
			a = newGenreTestAnalysis(t, store, func(audio string) (*http.Response, error) {
				calls++
				if err := os.WriteFile(verify, []byte(audio), 0o600); err != nil {
					t.Fatal(err)
				}
				streams, err := exec.Command(media.ffprobe, "-v", "error", "-show_entries",
					"stream=codec_type", "-of", "csv=p=0", verify).Output()
				if err != nil || strings.TrimSpace(string(streams)) != "audio" {
					t.Fatalf("segment must contain only audio: %s (%v)", streams, err)
				}
				return genreTestResponse(http.StatusOK, scores), nil
			})
			a.media = media
			a.limits = genreAudioLimits{32 << 20, 10}
			if _, err := a.detectTrackAudio(context.Background(), source, int64(len(original)), "discogs-test"); err != nil || calls != genreSegmentCount {
				t.Fatalf("segmented track with artwork: %d calls, %v", calls, err)
			}
			unchanged, err := os.ReadFile(source.Name())
			if err != nil || string(unchanged) != string(original) {
				t.Fatalf("original with artwork changed: %v", err)
			}
		})
	}
}

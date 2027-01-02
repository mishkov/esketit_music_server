package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	genreSegmentCount       = 5
	genreTotalSampleSeconds = 600
	genreMediaTimeout       = time.Minute
	genreSegmentAttempts    = 8
	genreMediaOutputLimit   = 64 << 10
	// Match the detector's content-based demuxer and decoder allowlists. In
	// particular, do not allow playlists, nested network inputs or external MOV references.
	genreAudioFormats = "mp3,aac,flac,wav,mov,mp4,m4a,3gp,3g2,mj2"
	genreAudioCodecs  = "mp3,mp3float,aac,aac_fixed,flac,pcm_u8,pcm_s8," +
		"pcm_s16le,pcm_s24le,pcm_s32le,pcm_s64le,pcm_f32le,pcm_f64le," +
		"pcm_s16be,pcm_s24be,pcm_s32be,pcm_s64be,pcm_f32be,pcm_f64be"
)

var (
	errGenreInvalidMedia = errors.New("audio could not be analyzed by the genre detector")
	errGenreMediaLimits  = errors.New("audio exceeds genre detector limits")
	errGenreMediaTimeout = errors.New("genre audio preparation timed out")
)

type genreAudioLimits struct {
	maxBytes   int64
	maxSeconds float64
}

type genreAudioInfo struct {
	duration      float64 // seconds in the first audio stream, not catalog metadata
	codec         string
	rawStream     bool // raw MP3/AAC lacks a reliable seek index
	bitsPerSample int
}

type genreAudioWindow struct {
	start, duration float64
}

type genreAudioProcessor interface {
	probe(context.Context, *os.File) (genreAudioInfo, error)
	measureSegment(context.Context, *os.File, float64) (float64, error)
	extract(context.Context, *os.File, genreAudioInfo, genreAudioWindow, string, int64, bool) error
}

type ffmpegGenreAudio struct {
	ffmpeg, ffprobe string
}

// Pass the already validated, open regular file to the child instead of reopening
// its catalog path. This preserves the local-file boundary even if the song is
// replaced while inference is running. Reset the shared descriptor before each use.
func runGenreMediaCommand(ctx context.Context, file *os.File, binary string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek genre audio: %w", err)
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.ExtraFiles = []*os.File{file}
	output := &genreCommandOutput{}
	cmd.Stdout = output
	// Keep diagnostics private and bounded. The messages below distinguish local
	// resource failures from invalid media without publishing raw FFmpeg output.
	stderr := &genreCommandOutput{}
	cmd.Stderr = stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if output.overflow || stderr.overflow {
		return nil, errors.New("genre audio tool exceeded its diagnostic output limit")
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.Exited() {
			return nil, classifyGenreMediaExit(stderr.Bytes(), exit.ExitCode())
		}
		return nil, fmt.Errorf("run genre audio tool: %w", err)
	}
	return output.Bytes(), nil
}

// Do not send arbitrary FFmpeg diagnostic text: it can contain catalog
// filenames, tags or other untrusted metadata. Retain the exit code and a
// fixed diagnostic category so Sentry distinguishes real causes.
type genreMediaCommandError struct {
	category string
	codec    string
	exitCode int
	cause    error
}

func (e *genreMediaCommandError) Error() string {
	return fmt.Sprintf("%s (media error: %s, exit %d)", e.cause, e.category, e.exitCode)
}
func (e *genreMediaCommandError) Unwrap() error { return e.cause }

func classifyGenreMediaExit(stderr []byte, exitCode int) error {
	cause := errGenreInvalidMedia
	category := "unclassified_media_error"
	for _, diagnostic := range []struct {
		pattern, category string
		local             bool
	}{
		{"No space left on device", "disk_full", true},
		{"Disk quota exceeded", "disk_quota", true},
		{"Input/output error", "io_error", true},
		{"Cannot allocate memory", "out_of_memory", true},
		{"Permission denied", "permission_denied", true},
		{"Too many open files", "file_descriptor_limit", true},
		{"Unknown encoder", "missing_encoder", true},
		{"Unknown decoder", "missing_decoder", true},
		{"Unrecognized option", "unsupported_option", true},
		{"Option not found", "unsupported_option", true},
		{"No such file or directory", "file_not_found", true},
		{"not on whitelist", "not_on_whitelist", false},
		{"Invalid data found", "invalid_data", false},
		{"Header missing", "missing_header", false},
		{"Error while decoding", "decode_error", false},
		{"Error submitting packet", "decode_error", false},
		{"Invalid argument", "invalid_argument", false},
	} {
		if bytes.Contains(stderr, []byte(diagnostic.pattern)) {
			category = diagnostic.category
			if diagnostic.local {
				cause = errors.New("genre audio tool encountered a local resource or dependency error")
			}
			break
		}
	}
	// Only recognized codec identifiers are safe to attach to telemetry.
	var codec string
	if category == "not_on_whitelist" {
		for _, candidate := range strings.Split(genreAudioCodecs+",mjpeg,png,h264,hevc,vp8,vp9,av1,opus,vorbis,alac", ",") {
			if bytes.Contains(stderr, []byte("Codec ("+candidate+") not on whitelist")) {
				codec = candidate
				break
			}
		}
	}
	return &genreMediaCommandError{category: category, codec: codec, exitCode: exitCode, cause: cause}
}

type genreCommandOutput struct {
	buffer   bytes.Buffer
	overflow bool
}

func (w *genreCommandOutput) Bytes() []byte { return w.buffer.Bytes() }

func (w *genreCommandOutput) Write(p []byte) (int, error) {
	if left := genreMediaOutputLimit - w.buffer.Len(); len(p) > left {
		_, _ = w.buffer.Write(p[:left])
		w.overflow = true
		return len(p), nil
	}
	return w.buffer.Write(p)
}

func genreInputArgs(codecs string) []string {
	return []string{"-max_alloc", "67108864", "-protocol_whitelist", "file", "-format_whitelist", genreAudioFormats,
		"-codec_whitelist", codecs, "-probesize", "5000000", "-analyzeduration", "5000000", "-threads", "1"}
}

func (m ffmpegGenreAudio) probe(ctx context.Context, file *os.File) (genreAudioInfo, error) {
	// FFprobe opens attached artwork decoders even with -select_streams a:0.
	// Permit only the common JPEG/PNG artwork codecs for this bounded probe.
	// Actual audio codec validation and FFmpeg extraction remain audio-only.
	args := append([]string{"-v", "error"}, genreInputArgs(genreAudioCodecs+",mjpeg,png")...)
	args = append(args, "-select_streams", "a:0", "-show_entries", "stream=codec_name,duration,bits_per_raw_sample:format=format_name,duration", "-of", "json", "-i", "/dev/fd/3")
	output, err := runGenreMediaCommand(ctx, file, m.ffprobe, args...)
	if err != nil {
		return genreAudioInfo{}, genreStage("genre.audio.ffprobe", err)
	}
	var result struct {
		Streams []struct {
			Codec         string `json:"codec_name"`
			Duration      string `json:"duration"`
			BitsPerSample string `json:"bits_per_raw_sample"`
		} `json:"streams"`
		Format struct {
			Name     string `json:"format_name"`
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if json.Unmarshal(output, &result) != nil {
		return genreAudioInfo{}, errors.New("invalid genre audio probe response")
	}
	if len(result.Streams) != 1 || result.Streams[0].Codec == "" {
		return genreAudioInfo{}, errGenreInvalidMedia
	}
	stream := result.Streams[0]
	if !strings.Contains(","+genreAudioCodecs+",", ","+stream.Codec+",") {
		return genreAudioInfo{}, errGenreInvalidMedia
	}
	duration, _ := strconv.ParseFloat(stream.Duration, 64)
	if !validGenreDuration(duration) {
		duration, _ = strconv.ParseFloat(result.Format.Duration, 64)
	}
	// Raw MP3/AAC duration can be a bitrate estimate (especially for VBR).
	// Walk compressed packets, without decoding or writing PCM, to measure the
	// timeline. Do the same for containers that do not report a duration.
	rawStream := result.Format.Name == "mp3" || result.Format.Name == "aac"
	if rawStream || !validGenreDuration(duration) {
		duration, err = m.packetDuration(ctx, file)
		if err != nil {
			return genreAudioInfo{}, genreStage("genre.audio.packet_duration", err)
		}
	}
	if !validGenreDuration(duration) {
		return genreAudioInfo{}, errGenreInvalidMedia
	}
	bitsPerSample, _ := strconv.Atoi(stream.BitsPerSample)
	return genreAudioInfo{duration: duration, codec: stream.Codec, rawStream: rawStream, bitsPerSample: bitsPerSample}, nil
}

func validGenreDuration(seconds float64) bool {
	return seconds > 0 && seconds < float64(math.MaxInt64)/1e6
}

func (m ffmpegGenreAudio) packetDuration(ctx context.Context, file *os.File) (float64, error) {
	args := append([]string{"-nostdin", "-v", "error", "-nostats", "-progress", "pipe:1"}, genreInputArgs(genreAudioCodecs)...)
	args = append(args, "-vn", "-i", "/dev/fd/3", "-map", "0:a:0", "-c:a", "copy", "-f", "null", "-")
	return m.progressDuration(ctx, file, args)
}

// Verify generated audio with the same strict PCM decoding as the detector,
// but discard samples instead of writing another file. Reset timestamps to
// the sample count so edit lists/gaps cannot distort the aggregation weights.
// Stop just beyond the window budget even if a damaged segment decodes longer.
func (m ffmpegGenreAudio) measureSegment(ctx context.Context, file *os.File, budget float64) (float64, error) {
	args := append([]string{"-nostdin", "-v", "error", "-xerror", "-nostats", "-progress", "pipe:1", "-filter_threads", "1"}, genreInputArgs(genreAudioCodecs)...)
	args = append(args, "-i", "/dev/fd/3", "-map", "0:a:0", "-af", "asetpts=N/SR/TB", "-c:a", "pcm_s32le", "-threads", "1", "-t", genreSeconds(budget+1), "-f", "null", "-")
	return m.progressDuration(ctx, file, args)
}

func (m ffmpegGenreAudio) progressDuration(ctx context.Context, file *os.File, args []string) (float64, error) {
	output, err := runGenreMediaCommand(ctx, file, m.ffmpeg, args...)
	if err != nil {
		return 0, err
	}
	var duration float64
	for _, line := range strings.Split(string(output), "\n") {
		if value, ok := strings.CutPrefix(line, "out_time_us="); ok {
			if us, err := strconv.ParseInt(value, 10, 64); err == nil {
				duration = float64(us) / 1e6
			}
		}
	}
	return duration, nil
}

func (m ffmpegGenreAudio) extract(ctx context.Context, file *os.File, source genreAudioInfo, window genreAudioWindow, output string, maxBytes int64, pcmFallback bool) error {
	codec, format := "copy", "wav"
	switch source.codec {
	case "mp3", "mp3float":
		format = "mp3"
	case "aac", "aac_fixed":
		format = "ipod" // M4A, also suitable for raw AAC inputs
	case "flac":
		// Stream copying FLAC can preserve the original STREAMINFO sample
		// count. Re-encode losslessly to get an accurate segment duration.
		codec, format = "flac", "flac"
		if source.bitsPerSample > 24 {
			// Some FLAC encoders cannot preserve 32-bit samples.
			codec, format = "pcm_s32le", "wav"
		}
	}
	if pcmFallback || (strings.HasPrefix(source.codec, "pcm_") && !strings.HasSuffix(source.codec, "le") && source.codec != "pcm_u8") {
		// The detector itself decodes to signed 32-bit PCM. This avoids lossy
		// re-encoding when the original stream cannot be remuxed into WAV.
		codec, format = "pcm_s32le", "wav"
	}
	args := append([]string{"-nostdin", "-y", "-v", "error", "-xerror", "-filter_threads", "1"}, genreInputArgs(genreAudioCodecs)...)
	// Raw streams can have unreliable byte-offset seeking, especially VBR
	// files without a seek table. Seek by timestamps on the output side. With
	// stream copying FFmpeg only walks compressed packets; the exceptional PCM
	// fallback decodes the prefix but never writes it to disk.
	if !source.rawStream {
		args = append(args, "-ss", genreSeconds(window.start))
	}
	args = append(args, "-vn", "-i", "/dev/fd/3")
	if source.rawStream {
		args = append(args, "-ss", genreSeconds(window.start))
	}
	args = append(args, "-map", "0:a:0", "-map_metadata", "-1", "-map_chapters", "-1",
		"-t", genreSeconds(window.duration), "-c:a", codec, "-threads", "1")
	if codec == "flac" {
		args = append(args, "-compression_level", "0")
	}
	// -fs is a soft cap (the last packet and muxer trailer can exceed it).
	// Always check the resulting file's actual byte size and duration before upload.
	args = append(args, "-fs", strconv.FormatInt(maxBytes, 10), "-f", format, output)
	_, err := runGenreMediaCommand(ctx, file, m.ffmpeg, args...)
	return err
}

func genreSeconds(seconds float64) string { return strconv.FormatFloat(seconds, 'f', 6, 64) }

// Center one window in each equal-duration bin. Leave a small packet-alignment
// margin so copied audio does not run past the bin's duration budget.
func genreSegmentWindow(sourceDuration, duration float64, index int) genreAudioWindow {
	center := sourceDuration * (float64(index) + 0.5) / genreSegmentCount
	return genreAudioWindow{start: center - duration/2, duration: duration}
}

func genreMediaContextError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errGenreMediaTimeout
	}
	return err
}

// Prepare at most one segment on disk. A bounded number of attempts shorten
// and recenter a window if output size, packet alignment or bitrate requires it.
func (a *genreAnalysis) prepareGenreSegment(ctx context.Context, source *os.File, info genreAudioInfo, output string, index int) (*os.File, int64, float64, error) {
	preparation, cancel := context.WithTimeout(ctx, genreMediaTimeout)
	defer cancel()
	budget := min(info.duration, a.limits.maxSeconds, float64(genreTotalSampleSeconds)) / genreSegmentCount
	duration := budget - min(0.25, budget*0.05)
	pcmFallback := false
	for attempt := 0; attempt < genreSegmentAttempts; attempt++ {
		if err := preparation.Err(); err != nil {
			return nil, 0, 0, genreSegmentStage("genre.audio.prepare", index+1, attempt+1, genreMediaContextError(ctx, err))
		}
		if err := removeFileForCleanup(output); err != nil {
			return nil, 0, 0, genreSegmentStage("genre.audio.cleanup", index+1, attempt+1, err)
		}
		window := genreSegmentWindow(info.duration, duration, index)
		err := a.media.extract(preparation, source, info, window, output, a.limits.maxBytes, pcmFallback)
		if err != nil {
			if errors.Is(err, errGenreInvalidMedia) && !pcmFallback {
				captureGenreError(ctx, genreSegmentStage("genre.audio.extract", index+1, attempt+1, err), "genre.audio.extract", map[string]string{"outcome": "retrying_pcm"})
				pcmFallback = true
				continue
			}
			return nil, 0, 0, genreSegmentStage("genre.audio.extract", index+1, attempt+1, genreMediaContextError(ctx, err))
		}
		segment, err := os.Open(output)
		if err != nil {
			return nil, 0, 0, genreSegmentStage("genre.audio.segment_open", index+1, attempt+1, err)
		}
		stat, err := segment.Stat()
		if err != nil {
			closeGenreSegment(ctx, segment, index+1)
			return nil, 0, 0, genreSegmentStage("genre.audio.segment_stat", index+1, attempt+1, err)
		}
		if stat.Size() > a.limits.maxBytes || stat.Size() == 0 {
			closeGenreSegment(ctx, segment, index+1)
			duration *= 0.5
			continue
		}
		measuredDuration, err := a.media.measureSegment(preparation, segment, budget)
		if err != nil {
			closeGenreSegment(ctx, segment, index+1)
			if errors.Is(err, errGenreInvalidMedia) {
				if stat.Size() >= a.limits.maxBytes-a.limits.maxBytes/10 {
					captureGenreError(ctx, genreSegmentStage("genre.audio.validate", index+1, attempt+1, err), "genre.audio.validate", map[string]string{"outcome": "retrying_smaller_window"})
					duration *= 0.5
					continue
				}
				if !pcmFallback {
					captureGenreError(ctx, genreSegmentStage("genre.audio.validate", index+1, attempt+1, err), "genre.audio.validate", map[string]string{"outcome": "retrying_pcm"})
					pcmFallback = true
					continue
				}
			}
			return nil, 0, 0, genreSegmentStage("genre.audio.validate", index+1, attempt+1, genreMediaContextError(ctx, err))
		}
		// Reject silently truncated output (e.g. FFmpeg stopped at -fs).
		// The tolerance covers codec packet rounding, not missing windows.
		if validGenreDuration(measuredDuration) && measuredDuration <= budget && measuredDuration >= duration-min(0.25, duration*0.1) {
			return segment, stat.Size(), measuredDuration, nil
		}
		closeGenreSegment(ctx, segment, index+1)
		if validGenreDuration(measuredDuration) && measuredDuration < duration {
			duration = measuredDuration * 0.8
		} else {
			duration *= 0.5
		}
	}
	return nil, 0, 0, genreSegmentStage("genre.audio.prepare", index+1, genreSegmentAttempts, errGenreMediaLimits)
}

func closeGenreSegment(ctx context.Context, segment *os.File, index int) {
	if err := segment.Close(); err != nil {
		captureGenreError(ctx, genreSegmentStage("genre.audio.segment_close", index, 0, err), "genre.audio.segment_close", nil)
	}
}

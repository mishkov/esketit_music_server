# Genre analysis: sampling and selective retry

## How sampling works

The server measures the opened, locally stored audio file's size and probes the
first audio stream with FFprobe. For raw MP3 and AAC, and streams whose duration
is unavailable, FFmpeg additionally walks packets into a null muxer to measure
the timeline without decoding to PCM. Files that fit both detector limits are
sent unchanged in a single request.

For an over-limit track, the server divides the recording's timeline into five
equal regions and takes one centered window per region. Its total duration
budget is the minimum of the track duration, the configured detector duration
limit and 600 seconds. Each window gets one fifth of that budget, with a small
margin for packet boundaries. For example, a 2,239-second recording yields
windows of approximately two minutes centered at 10%, 30%, 50%, 70% and 90%
of the recording. If a window exceeds the byte limit or is truncated by the
FFmpeg output cap, the server shortens and recenters it, then verifies it again.
It does not replace one missed region with extra audio from another region.
Each generated segment is strictly decoded to a null muxer to validate it and
measure its actual sample duration, with no intermediate PCM file.

MP3, AAC and suitable PCM are stream copied; FLAC is encoded losslessly to avoid
stale sample counts in copied FLAC headers. Unsupported remux operations can
fall back to the detector's own signed 32-bit PCM representation. Raw MP3/AAC
stream copying seeks by walking compressed packets rather than relying on
potentially inaccurate VBR byte offsets. If a raw stream needs the PCM
fallback, the decoder also walks the prefix for accurate seeking but discards
it. Only the chosen window is written;
there is no whole-recording temporary PCM file. Audio remains at its source
sample rate and channel count. Original stored files are never modified.

The server sends the five verified segments sequentially. Every segment must
return the same model version and the same set of 400 unique labels. Scores
are weighted by each segment's measured duration, not its rank or the planned
window size. The original, unchanged persistence transaction writes a single
1,600-byte score vector for the current audio revision only after all five
requests succeed. Listener responses and similarity scoring are unchanged.

Preparation uses a private temporary directory and one segment at a time.
Each probe and each window preparation has a one-minute deadline; there are at
most eight extraction attempts per window. FFmpeg uses bounded diagnostics,
single-threaded codecs, restricted local-file protocols and the detector's
format and codec allowlists. FFprobe additionally permits JPEG and PNG artwork
decoders because some versions open them even when only audio metadata is
requested. The selected audio codec is still checked against the original audio
allowlist, and FFmpeg extraction and validation retain that audio-only
allowlist. Artwork is never included in generated segments.
The tools receive the already opened source descriptor,
not a reopened catalog path. FFmpeg's output size cap is approximate (a final
packet or trailer can overshoot); the actual generated file is checked before
any upload. All segments and their directory are removed when the track finishes,
fails or is canceled. As with other temporary files, a forced kill or machine
crash may leave a private directory on disk; remove abandoned `esketit-genre-*`
directories from the service's temp directory only when the worker is stopped.

The detector's request timeout, scan backoff, terminal HTTP 413/422 failure
handling and one-hour retry for HTTP 408/504 still apply. Local preparation
timeouts also receive a one-hour retry; missing tools, local resource failures
and invalid detector responses pause the scan with its existing backoff.
With `SENTRY_DSN` configured on the music server, Sentry captures every
failed scan and track, including terminal failures, scheduled retries,
detector connection/health failures and HTTP overload responses, FFmpeg
extraction/validation failures that trigger local fallbacks, persistence,
aggregation, and cleanup errors. Filter on `component:genre_analysis` and
the `operation` tag; events include track ID, audio/model/analysis revision,
input size, segment number and measured size/duration when available,
attempt number, HTTP status, retry outcome, and fixed diagnostic categories
with FFmpeg exit code and recognized codec identifiers. Events group by stage
and error category or HTTP status, rather than track ID. Raw tool output,
file names, media bytes, response bodies and credentials remain private.
Normal cancellation, successful runs, and routine window resizing are not
reported as errors. Existing failure reasons and retry policies are unchanged.
Existing terminal records are not sent retroactively; reports occur on new
attempts. Server logs retain scheduler and retry status messages.
Successful segment responses are not checkpointed: a retry starts the track
again. The five-minute scan budget is checked between tracks, so one segmented
track can take longer than the scan budget (up to five existing HTTP timeouts
plus bounded local preparation). The sampler is an approximation of the whole
recording: packet alignment, container timestamps, and shortened windows can
change coverage. Some extremely small configured limits, corrupt files, or
segments too short for the model may still fail rather than publish an incomplete
vector.

## Deployment

Only the music server needs updating. The detector API and model, SQLite schema,
client API, and default `GENRE_ANALYSIS_REVISION=v1` are unchanged. **Keep the
currently deployed analysis revision and detector model version unchanged** to
avoid a full catalog backfill.

- Native systemd deployment: FFmpeg and FFprobe are both installed by the
  `ffmpeg` package, which is already part of the [VPS setup](MANUAL-SETUP.md).
  Verify both are available (`ffmpeg -version`, `ffprobe -version`); if needed,
  run `sudo apt install -y ffmpeg`. Follow the existing server update procedure.
- Docker deployment: both binaries already ship in the server image. Follow the
  normal `sudo ./deploy/compose.sh update` procedure once the version is released,
  or `sudo ./deploy/compose.sh update --build` to build the updated checkout.
- No new mandatory environment settings. If the detector's limits differ from
  its defaults, configure the same values in the music server's environment
  (`/etc/esketit_music_server/server.env` for systemd, or
  `/opt/esketit-compose/server.env` for Compose).

| Setting | Default | Description |
| --- | --- | --- |
| `GENRE_MAX_INPUT_BYTES` | `33554432` | Maximum detector request size in bytes; integer 1–268435456 |
| `GENRE_MAX_AUDIO_SECONDS` | `600` | Maximum detector request duration in seconds; integer 3–3600. Sampled tracks always use at most 600 seconds in total. |
| `FFPROBE_BINARY` | `ffprobe` | Optional path to FFprobe if it is not on the service's PATH |
| `FFMPEG_BINARY` | `ffmpeg` | Existing FFmpeg path setting shared with audio validation/import |
| `GENRE_SCAN_INTERVAL` | `1h` | Existing scheduler frequency; optionally use `30s` temporarily to drain a retry queue |

Use a temporary directory with enough free space for one segment (allow room
for container overhead above the configured byte cap). Apply environment
changes using a service restart on systemd or the usual Compose install/update
procedure. Never increase `GENRE_ANALYSIS_REVISION` just to retry failures.

## Selectively retry the 11 terminal limit failures

After deploying the new server, inspect the current failed rows, not historical
failures for a replaced file. The examples below assume the native VPS database
at `/var/lib/esketit_music_server/tracks_db.sqlite` and the standard service
account `esketit_music_server`. Adjust these if your installation differs.
For Docker, open the equivalent SQLite shell as the container's service user:
find the API container with `sudo docker ps --filter label=com.docker.compose.service=api`
(select your Esketit instance), then use
`sudo docker exec -it <api-container> sqlite3 -readonly /data/tracks_db.sqlite`
for the preview (omit `-readonly` for the targeted update in step 2).

1. Preview the candidates in a read-only shell:

   ```bash
   sudo sqlite3 -readonly -header -column /var/lib/esketit_music_server/tracks_db.sqlite
   ```

   ```sql
   SELECT t.id, f.model_version, f.analysis_revision, f.reason
   FROM track_genre_failures f
   JOIN tracks t ON t.id = f.track_id AND t.audio_revision = f.audio_revision
   WHERE t.publication_status = 'published'
     AND t.audio_file_path GLOB '/api/songs/*'
     AND f.reason = 'audio exceeds genre detector limits'
     AND f.retry_at IS NULL
     AND NOT EXISTS (
       SELECT 1 FROM track_genre_analyses a
       WHERE a.track_id = t.id AND a.audio_revision = t.audio_revision
     )
   ORDER BY t.id;
   ```

   Confirm that the rows are the intended 11 track IDs and have the expected
   model and analysis revision. If the count differs, investigate first; the
   database may have changed since the original incident. Use `.quit` to exit.

2. Use the verified database backup made by the deployment update, or make a
   fresh SQLite backup before the following targeted write. Open the database
   as the service account (or use the Docker shell above), avoiding ownership
   changes to its WAL and SHM files:

   ```bash
   sudo -u esketit_music_server sqlite3 -header -column /var/lib/esketit_music_server/tracks_db.sqlite
   ```

   ```sql
   .timeout 5000
   BEGIN IMMEDIATE;
   WITH candidates AS MATERIALIZED (
     SELECT t.id
     FROM track_genre_failures f
     JOIN tracks t ON t.id = f.track_id AND t.audio_revision = f.audio_revision
     WHERE t.publication_status = 'published'
       AND t.audio_file_path GLOB '/api/songs/*'
       AND f.reason = 'audio exceeds genre detector limits'
       AND f.retry_at IS NULL
       AND NOT EXISTS (
         SELECT 1 FROM track_genre_analyses a
         WHERE a.track_id = t.id AND a.audio_revision = t.audio_revision
       )
   )
   UPDATE track_genre_failures
   SET retry_at = 0
   WHERE track_id IN (SELECT id FROM candidates)
     AND (SELECT COUNT(*) FROM candidates) = 11
   RETURNING track_id;
   ```

   Check the returned IDs against step 1. If all 11 match, run `COMMIT;`.
   Otherwise run `ROLLBACK;` and investigate. The count guard prevents an
   unexpected number of failures from being requeued. If you have a different
   verified list of IDs, restrict the candidates to that explicit list and
   adjust the count accordingly. This update changes only retry scheduling:
   it does not delete analyses, change revision keys, reset other failure
   reasons or select any current-audio successful result. Exit with `.quit`.

3. The next background scan retries the selected tracks. To trigger a scan
   immediately, restart the updated music server:

   ```bash
   sudo systemctl restart esketit_music_server.service
   sudo journalctl -u esketit_music_server.service -f
   ```

   For Compose deployments, use `sudo docker restart <api-container>` and
   `sudo docker logs -f <api-container>` instead, substituting the container
   selected above. These restarts are optional; the normal scheduler also
   picks up requeued failures without restarting.

   A shorter `GENRE_SCAN_INTERVAL=30s` is optional if you want subsequent batches
   to drain faster; restore the normal interval when finished. The scheduler
   may also process other independently pending or outdated tracks as usual.
   Already successful analyses for the unchanged model, analysis revision and
   audio revision are not rescheduled.

4. Monitor progress using the read-only SQLite shell:

   ```sql
   SELECT COUNT(*) AS analyzed_tracks, MAX(a.analyzed_at) AS latest_analysis_utc
   FROM track_genre_analyses a
   JOIN tracks t ON t.id = a.track_id AND t.audio_revision = a.audio_revision
   WHERE t.publication_status = 'published';

   SELECT t.id, f.reason, f.retry_at
   FROM track_genre_failures f
   JOIN tracks t ON t.id = f.track_id AND t.audio_revision = f.audio_revision
   WHERE t.publication_status = 'published'
     AND f.reason = 'audio exceeds genre detector limits'
   ORDER BY t.id;
   ```

   Each success removes the corresponding failure record. If the initial
   successful count was still 4,505 and all 11 retries succeed, with no other
   catalog changes or new analyses, the count becomes 4,516. The remaining
   failures from other causes are not addressed by this retry procedure.

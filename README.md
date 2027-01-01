# Esketit Music Server

## Install with Docker Compose

Use an Ubuntu 24.04 VPS with a public IPv4 or IPv6 address and SSH access.
Allow inbound TCP 80 and 443 in the VPS firewall. If you have a hostname,
point its DNS records at the VPS. Otherwise, pass the bare public IP to
`install`; Caddy requests a short-lived Let's Encrypt certificate for it.

```bash
sudo apt update
sudo apt install -y docker.io docker-buildx docker-compose-v2 git curl python3
git clone https://github.com/mishkov/esketit_music_server.git
cd esketit_music_server
sudo ./deploy/compose.sh install music.example.com
```

Enter the admin email and a unique password of at least eight characters when
prompted. Enter an email for the public privacy contact or leave it blank to
use the admin email you just entered. Then read and accept the server's
privacy policy. The installer creates the account before starting the public proxy.
It prints the HTTPS address when the certificate and API pass verification.
Use that address in the Esketit Music app. From another machine, verify
reachability with `curl -fsS https://music.example.com/healthz`.

For automatic genre detection, follow [Add-ons](#add-ons) after installation.

The installer pulls a published image by default. To try the current checkout
before an image is published, add `--build` to the install command.

## Status, update and rollback

```bash
sudo ./deploy/compose.sh status
sudo ./deploy/compose.sh update           # Or: update v1.2.0
sudo ./deploy/compose.sh rollback
```

`status` shows the containers and checks the API and Caddy's HTTPS certificate
on the VPS.
Updates verify a SQLite backup before starting the new image. Use
`rollback --restore-db` if you also need the pre-update database. Restoring it
reverts writes made since the backup. For a build from your checkout, use
`update --build`.

Docker volumes hold the database, media and Caddy certificates. Instance
configuration and SQLite backups live in `/opt/esketit-compose`. To apply
optional server settings from [`.env.example`](.env.example), edit
`/opt/esketit-compose/server.env` and rerun `install` with the same address.

[Manual systemd setup, updates and recovery](deploy/MANUAL-SETUP.md) ·
[Catalog MCP setup](MCP.md)

## Add-ons

### Automatic genre detection

Install the standalone `detect-genre-service` on the VPS. Follow its README
to provision the model files, private `esketit-genre` bridge, and shared
token. From the detector checkout, start it with:

```bash
sudo docker compose up -d --build --wait --wait-timeout 180
```

In `/opt/esketit-compose/server.env`, set:

```dotenv
GENRE_SERVICE_URL=http://detect-genre-service:8080
GENRE_SERVICE_TOKEN=<the detector's GENRE_SERVICE_TOKEN>
```

Rerun the main installer with the same public address to join the bridge
and apply the settings. Subsequent Esketit updates and rollbacks retain the network.

```bash
sudo ./deploy/compose.sh install music.example.com --genre-network
```

For a detector on another host, set its private HTTPS origin and rerun install
as usual. For a native same-host install, use a loopback address in the
[systemd environment file](deploy/MANUAL-SETUP.md#optional-integrations).

Esketit checks for new or outdated results at startup and once per hour in
the background. Set `GENRE_SCAN_INTERVAL=30s` while debugging. Keep
`GENRE_ANALYSIS_REVISION` stable and change it when you want to reanalyze the
catalog with the same detector model. A change to the model version also
triggers a backfill. Each scan handles a bounded batch of published tracks
whose audio is stored locally.

The music server probes the actual first audio stream and file size before
inference. Tracks within `GENRE_MAX_INPUT_BYTES` (32 MiB by default) and
`GENRE_MAX_AUDIO_SECONDS` (600 seconds by default) are uploaded unchanged.
Larger or longer tracks are analyzed through five nonoverlapping, evenly
spaced windows, with at most 600 seconds of sampled audio in total. The server
sends one segment at a time and stores the duration-weighted average of all
400 genre scores only after every segment succeeds. The model version, analysis
revision and listener API are unchanged. FFmpeg and FFprobe are included in
the standard Docker image and native `ffmpeg` package.

See the [genre analysis runbook](deploy/GENRE-ANALYSIS.md) for deployment,
configuration, sampling limitations and selectively retrying terminal
size/duration failures without invalidating existing analyses.

Playlists, uploads, playback, and Esketit's public health check continue while
the detector is stopped. Pending tracks resume when the detector returns.
Listener track responses show the five highest-scoring labels, and
`GET /api/tracks/{id}` also reports the analysis status. Clear
`GENRE_SERVICE_URL` to pause automatic analysis.

## Server privacy policy

The public page at `/privacy-policy` always shows the effective policy. Migration
installs [the bundled Markdown template](privacy-policy-template.md) as the
first active version for both new and existing databases. First-time setup
saves the chosen public contact on that version. Existing databases migrate
with an empty contact for the initial version.
Publish a policy that reflects your server's operator, configured integrations,
and data retention. The built-in admin role can list, read, download, and
schedule versions through the [privacy policy API](openapi.yaml). Every new
version requires a public contact email and takes effect at midnight UTC on
its selected date. Drafts are held by the console.

Deploy compatible clients with the server. Guests send their accepted version
in `X-Privacy-Policy-Version`. Signed-in listeners record acceptance with
`POST /api/privacy-policy/acceptance`. Ordinary API calls return HTTP 428 while
acceptance is pending. Login, token refresh, and account deletion remain
available during that time.

## Container releases

Increase [`VERSION`](VERSION) in every pull request to `main`. After merge,
GitHub Actions publishes the versioned image for Linux x86-64 and ARM64 and
updates `latest`, which the installer pulls by default.

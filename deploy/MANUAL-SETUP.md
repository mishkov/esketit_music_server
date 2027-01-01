# Manual Esketit Music Server setup

## Set up your own instance

This guide starts with a fresh Ubuntu 24.04 LTS VPS (x86-64 or ARM64), SSH and
sudo access, and a DNS name you control. The Go API runs under systemd and stores
its catalog in SQLite. Caddy serves the public HTTPS address and manages
certificate issuance and renewal.

Connect with `ssh ubuntu@VPS_IP`, using your provider's SSH username and the
VPS's public IP. Run the commands on the VPS unless a step says otherwise.
Replace `music.example.com` with your own hostname throughout.

### 1. Point DNS at the VPS and open the firewall

Create a DNS `A` record for your hostname pointing to the VPS's public IPv4
address. Add an `AAAA` record only if the VPS also serves that hostname over
public IPv6. If your DNS provider offers a proxy mode, start with DNS-only so
Caddy can validate the domain directly.

Allow inbound TCP on your SSH port, 80 and 443 in your VPS provider's firewall.
Apply the same rules on the VPS. Replace `22` if SSH uses a different port, and
keep your SSH session open while you test a second login.

```bash
sudo apt update
sudo apt install -y ca-certificates curl dnsutils ffmpeg git jq openssl python3 ufw unzip
sudo ufw default deny incoming
sudo ufw allow 22/tcp
sudo ufw allow 80/tcp
sudo ufw allow 443/tcp
sudo ufw enable
sudo ufw status
dig +short A music.example.com
dig +short AAAA music.example.com
```

Port 8080 must stay closed to public traffic on IPv4 and IPv6. The Go server
listens on all interfaces on that port. Caddy connects to it over loopback.

### 2. Install the runtime tools and Go

Startup checks require FFmpeg, yt-dlp and a JavaScript runtime. FFmpeg was
installed above. Install the upstream yt-dlp executable and Deno (at least
2.3.0) where the systemd service can run them. The yt-dlp executable below
uses the VPS's Python 3. [yt-dlp installation](https://github.com/yt-dlp/yt-dlp/wiki/Installation)
[Deno releases](https://github.com/denoland/deno/releases)

```bash
(
  set -e
  downloads=$(mktemp -d)
  trap 'rm -rf -- "$downloads"' EXIT

  curl -fsSL https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp \
    -o "$downloads/yt-dlp"
  curl -fsSL "https://github.com/denoland/deno/releases/latest/download/deno-$(uname -m)-unknown-linux-gnu.zip" \
    -o "$downloads/deno.zip"
  unzip -q "$downloads/deno.zip" deno -d "$downloads"
  sudo install -m 0755 "$downloads/yt-dlp" "$downloads/deno" /usr/local/bin/
)

/usr/local/bin/yt-dlp --version
/usr/local/bin/deno --version
/usr/bin/ffmpeg -version | head -n 1
/usr/bin/ffprobe -version | head -n 1
```

Install Go 1.26 or newer. Set the filename and SHA-256 checksum below from the
download page for your VPS architecture (`linux-amd64` or `linux-arm64`).
[Go downloads](https://go.dev/dl/)

```bash
go_archive='go1.26.X.linux-amd64.tar.gz'
go_sha256='REPLACE_WITH_PUBLISHED_SHA256'
curl -fSLO "https://go.dev/dl/$go_archive"
printf '%s  %s\n' "$go_sha256" "$go_archive" | sha256sum --check &&
  sudo tar -C /usr/local -xzf "$go_archive"
export PATH="/usr/local/go/bin:$PATH"
go version
```

### 3. Build the server and configure storage

Clone this repository as your SSH user. If you want a specific revision,
check it out before building.

```bash
git clone https://github.com/mishkov/esketit_music_server.git
cd esketit_music_server
./build_server.sh --current-machine

revision=$(git rev-parse HEAD)
release="/opt/esketit_music_server/releases/$revision"
sudo install -d -m 0755 "$release"
sudo install -m 0755 esketit_music_server "$release/esketit_music_server"
printf '%s\n' "$revision" | sudo tee "$release/REVISION" >/dev/null
sudo ln -s "$release" /opt/esketit_music_server/current

sudo useradd --system --user-group --home-dir /var/lib/esketit_music_server \
  --shell /usr/sbin/nologin esketit_music_server
sudo install -d -o esketit_music_server -g esketit_music_server -m 0750 \
  /var/lib/esketit_music_server \
  /var/lib/esketit_music_server/media/songs \
  /var/lib/esketit_music_server/media/album_covers \
  /var/lib/esketit_music_server/media/author_photos
```

If the VPS runs out of memory while compiling, build the same revision on
another machine with `TARGET_OS=linux TARGET_ARCH=amd64 ./build_server.sh`
(use `arm64` for ARM64). Copy the resulting binary into the VPS checkout and
continue with the installation commands.

Generate a signing secret and save it in the root-owned environment file. Do
this once per instance and keep the secret across restarts and upgrades.
SQLite and its schema are created at startup.

```bash
sudo install -d -m 0755 /etc/esketit_music_server
sudo install -m 0600 /dev/null /etc/esketit_music_server/server.env
auth_secret=$(openssl rand -hex 32)
{
  printf 'AUTH_SECRET=%s\n' "$auth_secret"
  cat <<'EOF'
TRACKS_DB_PATH=/var/lib/esketit_music_server/tracks_db.sqlite
SONGS_DIR=/var/lib/esketit_music_server/media/songs
ALBUM_COVERS_DIR=/var/lib/esketit_music_server/media/album_covers
AUTHOR_PHOTOS_DIR=/var/lib/esketit_music_server/media/author_photos
YTDLP_BINARY=/usr/local/bin/yt-dlp
YTDLP_JS_RUNTIME=deno:/usr/local/bin/deno
FFMPEG_BINARY=/usr/bin/ffmpeg
LOG_MODE=error-only
LOG_BODIES=false
# CORS_ALLOW_ORIGIN=https://console.example.com
EOF
} | sudo tee /etc/esketit_music_server/server.env >/dev/null
unset auth_secret
```

If a browser client or admin console runs on a separate origin, set
`CORS_ALLOW_ORIGIN` to that client's exact origin, including its scheme and any
non-default port. Omit the path and trailing slash. See
[`.env.example`](../.env.example) for optional provider settings.

### 4. Start the API and register the first admin

Run `sudoedit /etc/systemd/system/esketit_music_server.service` and paste the
unit below.

```ini
[Unit]
Description=Esketit Music Server
Wants=network-online.target
After=network-online.target

[Service]
User=esketit_music_server
Group=esketit_music_server
WorkingDirectory=/var/lib/esketit_music_server
EnvironmentFile=/etc/esketit_music_server/server.env
ExecStart=/opt/esketit_music_server/current/esketit_music_server
Restart=on-failure
RestartSec=5
TimeoutStopSec=45
UMask=0027
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemd-analyze verify /etc/systemd/system/esketit_music_server.service
sudo systemctl daemon-reload
sudo systemctl enable --now esketit_music_server.service
curl -fsS http://127.0.0.1:8080/healthz
```

Wait for `{"status":"ok"}`. The first account in an empty database automatically
gets the `admin` role. Create your account over loopback before enabling the
public proxy, using a unique password of at least eight characters. The command
asks for a public privacy contact, defaults to the admin email you enter, and
displays the policy for acceptance.

```bash
(
  set -euo pipefail
  read -r -p 'Admin email: ' admin_email
  read -r -s -p 'Admin password: ' admin_password
  printf '\n'
  read -r -p "Privacy policy contact email (leave empty to use ${admin_email}): " privacy_contact_email
  privacy_contact_email=${privacy_contact_email:-$admin_email}
  privacy=$(curl -fsS http://127.0.0.1:8080/api/privacy-policy)
  jq -r '.markdown' <<< "$privacy"
  printf 'Public privacy contact will be %s.\n' "$privacy_contact_email"
  read -r -p "Type 'agree' to accept the privacy policy: " agreement
  test "$agreement" = agree
  privacy_version=$(jq -er '.version' <<< "$privacy")
  printf '%s' "$admin_password" \
    | jq -Rs --arg email "$admin_email" --arg contact "$privacy_contact_email" \
        '{email: $email, password: ., privacyPolicyContactEmail: $contact}' \
    | curl -fsS http://127.0.0.1:8080/api/auth/register \
        -H "X-Privacy-Policy-Version: $privacy_version" \
        -H 'Content-Type: application/json' --data-binary @- \
    | jq -e '.user | select(any(.roles[]; .name == "admin")) | {id, email, roles: [.roles[].name]}'
)
```

Confirm the output shows `"roles": ["admin"]` before continuing.

### 5. Enable HTTPS with Caddy

Install Caddy from its stable APT repository and edit its configuration.
[Caddy installation on Ubuntu](https://caddyserver.com/docs/install#debian-ubuntu-raspbian)

```bash
sudo apt install -y gnupg
curl -fsSL https://dl.cloudsmith.io/public/caddy/stable/gpg.key \
  | sudo gpg --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
curl -fsSL https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt \
  | sudo tee /etc/apt/sources.list.d/caddy-stable.list >/dev/null
sudo chmod a+r /usr/share/keyrings/caddy-stable-archive-keyring.gpg
sudo apt update
sudo apt install -y caddy
sudoedit /etc/caddy/Caddyfile
```

On the fresh host, replace the default Caddyfile with the following. Use your
hostname as the site address to activate automatic HTTPS.
[Caddy automatic HTTPS](https://caddyserver.com/docs/automatic-https)

```caddyfile
music.example.com {
	@agentInternal path /api/agent-internal /api/agent-internal/*
	respond @agentInternal 404

	reverse_proxy 127.0.0.1:8080
}
```

```bash
sudo caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
sudo systemctl enable --now caddy
sudo systemctl reload caddy
```

Caddy obtains a publicly trusted certificate, renews it automatically and
redirects HTTP to HTTPS. Keep ports 80 and 443 reachable and preserve Caddy's
data directory across restarts.

### 6. Verify the public address

Run these checks from your own machine, outside the VPS.

```bash
curl -fsS --max-time 15 https://music.example.com/healthz
curl -sSI --max-time 15 http://music.example.com/healthz
curl -fsS --max-time 15 https://music.example.com/privacy-policy
# This connection should fail.
curl --connect-timeout 5 --max-time 10 http://music.example.com:8080/healthz
```

The HTTPS health check returns `{"status":"ok"}` with certificate verification
enabled. The HTTP response should redirect to the same path on HTTPS. The
privacy policy endpoint returns the public policy webpage.

Use `https://music.example.com` as the server address in the Esketit Music app.
For clients that take an API base URL, use `https://music.example.com/api/`.
The admin console accepts that URL via `ESKETIT_API_BASE_URL` at build time.
The API reference is available at `https://music.example.com/api/docs`.

If a check fails, run these on the VPS.

```bash
sudo journalctl -u esketit_music_server.service -n 60 --no-pager
sudo journalctl -u caddy -n 60 --no-pager
```

- If loopback health fails, check `AUTH_SECRET`, directory ownership and the
  executable paths in the environment file.
- If loopback works and HTTPS fails, check that the public `A` and any `AAAA`
  records point to the VPS, ports 80 and 443 are reachable, and Caddy's logs show
  successful certificate issuance.

### Optional integrations

- For MCP, set a separate `MCP_ACCESS_TOKEN` and
  `MCP_PUBLIC_URL=https://music.example.com` in the server environment file.
  Restart the service and follow the [MCP setup guide](../MCP.md) to select its
  acting user.
- For the AI worker, follow the [agent VPS runbook](../agent/VPS-SETUP.md) after the
  Go API is healthy.
- For genre detection, run the detector independently with a private listener.
  Set `GENRE_SERVICE_URL` and the matching `GENRE_SERVICE_TOKEN` in
  `/etc/esketit_music_server/server.env`, then restart the main server.
  Use the detector's loopback address for a native same-host install, or a
  private HTTPS origin for a separate host. See [Add-ons](../README.md#add-ons)
  for scheduling and backfill settings, and the [genre analysis runbook](GENRE-ANALYSIS.md)
  for sampling limits and selective retry instructions.

## Update an existing instance

These commands use the paths from the setup guide and work on x86-64 and ARM64.
Choose a maintenance window. The existing server stays up during the build and
stops for the database backup and restart. Keep a backup of your media and
`/etc/esketit_music_server/server.env` before updating. The new server applies
any SQLite migrations on startup.

### Build and deploy

Run this from a clean server checkout on the VPS. Replace `origin/main` with a
specific tag or commit if you want to deploy a pinned revision.

```bash
sudo apt update
sudo apt install -y sqlite3

(
  set -euo pipefail
  export PATH="/usr/local/go/bin:$PATH"
  app_root=/opt/esketit_music_server
  data_root=/var/lib/esketit_music_server
  service=esketit_music_server.service
  db="$data_root/tracks_db.sqlite"

  test -z "$(git status --porcelain)"
  git fetch origin --tags
  git switch --detach origin/main
  revision=$(git rev-parse HEAD)
  previous_release=$(readlink -f "$app_root/current")
  previous_revision=$(cat "$previous_release/REVISION")
  if [[ "$previous_revision" == "$revision" ]]; then
    printf 'Revision %s is already deployed.\n' "$revision"
    exit 0
  fi

  ./build_server.sh --current-machine
  release=$(sudo mktemp -d "$app_root/releases/$revision.XXXXXXXX")
  sudo install -m 0755 esketit_music_server "$release/esketit_music_server"
  printf '%s\n' "$revision" | sudo tee "$release/REVISION" >/dev/null
  sudo chmod 0755 "$release"

  sudo test -s "$db"
  sudo install -d -m 0700 "$data_root/backups"
  backup_dir=$(sudo mktemp -d "$data_root/backups/before-$revision.XXXXXXXX")
  backup="$backup_dir/tracks_db.sqlite"
  printf 'Previous release: %s\nDatabase backup: %s\n' "$previous_release" "$backup"

  sudo systemctl stop "$service"
  if ! sudo sqlite3 "$db" ".backup '$backup'" ||
     [[ "$(sudo sqlite3 "$backup" 'PRAGMA integrity_check;')" != ok ]]; then
    sudo systemctl start "$service"
    printf 'Backup failed. The previous release was restarted.\n' >&2
    exit 1
  fi

  sudo ln -sfnT "$release" "$app_root/current"
  sudo systemctl start "$service"
  curl -fsS --retry 30 --retry-connrefused --retry-delay 1 --max-time 2 \
    http://127.0.0.1:8080/healthz
  cat "$app_root/current/REVISION"
)
```

Save the previous release and backup paths printed by the command. From your
own machine, check that HTTPS still works and that the policy is available.

```bash
curl -fsS --max-time 15 https://music.example.com/healthz
curl -fsS --max-time 15 https://music.example.com/privacy-policy
```

The health endpoint should return `{"status":"ok"}`. If it fails, check the
[service and proxy logs](#6-verify-the-public-address). If you run the optional
AI worker, use the [worker runbook](../agent/VPS-SETUP.md#3-install-the-matching-python-worker)
to install the matching revision and restart `esketit-agent.service`.

### Roll back a failed update

Use the previous release path printed during deployment. Check the release's
migration notes before starting an older binary against the current database.
If the older release requires the pre-update schema, restore the verified
snapshot while the API is stopped. This reverts database changes made after
the backup. Use the corresponding media backup if files changed in that
interval. [SQLite backup and restore commands](https://www.sqlite.org/cli.html)

```bash
# Run this database restore only if the rollback requires it.
(
  set -euo pipefail
  data_root=/var/lib/esketit_music_server
  db="$data_root/tracks_db.sqlite"
  backup='PASTE_DATABASE_BACKUP_PATH'
  sudo test -s "$backup"
  test "$(sudo sqlite3 "$backup" 'PRAGMA integrity_check;')" = ok
  sudo test -s "$db"

  sudo systemctl stop esketit_music_server.service
  saved=$(sudo mktemp -d "$data_root/backups/before-restore.XXXXXXXX")
  sudo sqlite3 "$db" ".backup '$saved/tracks_db.sqlite'"
  sudo sqlite3 "$db" ".restore '$backup'"
  printf 'Database before restore: %s/tracks_db.sqlite\n' "$saved"
)
```

Point `current` back at the previous binary and start it.

```bash
(
  set -euo pipefail
  service=esketit_music_server.service
  previous_release='PASTE_PREVIOUS_RELEASE_PATH'
  test -x "$previous_release/esketit_music_server"
  sudo systemctl stop "$service"
  sudo ln -sfnT "$previous_release" /opt/esketit_music_server/current
  sudo systemctl reset-failed "$service"
  sudo systemctl start "$service"
  curl -fsS --retry 30 --retry-connrefused --retry-delay 1 --max-time 2 \
    http://127.0.0.1:8080/healthz
)
```

Repeat the HTTPS checks after rollback.

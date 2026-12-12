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

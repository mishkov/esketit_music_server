#!/usr/bin/env bash
set -euo pipefail

test_dir=$(mktemp -d)
export ESKETIT_COMPOSE_DIR="$test_dir"
export ESKETIT_IMAGE=esketit-compose-smoke:local
export ESKETIT_PUBLIC_URL=https://music.example.com:18443
project_suffix=$(basename "$test_dir" | tr '[:upper:]' '[:lower:]' | tr -cd '[:alnum:]_-')
compose=(docker compose --project-name "esketit-smoke-$project_suffix" --env-file /dev/null
         -f deploy/docker/compose.yaml -f "$test_dir/ports.yaml")

cleanup() {
  result=$?
  if ((result != 0)); then
    "${compose[@]}" logs --tail 60 >&2 || true
  fi
  "${compose[@]}" down -v || true
  rm -rf -- "$test_dir"
}
trap cleanup EXIT

cat > "$test_dir/ports.yaml" <<'YAML'
services:
  caddy:
    ports: !override
      - "127.0.0.1:18443:443"
YAML

cat > "$test_dir/Caddyfile" <<'CADDY'
{
	admin off
	skip_install_trust
}

music.example.com {
	tls internal
	@agentInternal path /api/agent-internal /api/agent-internal/*
	respond @agentInternal 404
	reverse_proxy api:8080
}
CADDY

printf 'AUTH_SECRET=%s\n' "$(openssl rand -hex 32)" > "$test_dir/server.env"
docker buildx build --load -f deploy/docker/Dockerfile -t "$ESKETIT_IMAGE" .
"${compose[@]}" up -d --wait --wait-timeout 60 api
api_container=$("${compose[@]}" ps -q api)
docker inspect --format '{{json .HostConfig.PortBindings}}' "$api_container" \
  | jq -e '(. // {}) | length == 0'

privacy_version=$("${compose[@]}" exec -T api curl -fsS http://127.0.0.1:8080/api/privacy-policy | jq -er '.version')
printf '%s' '{"email":"admin@example.com","password":"testing-password","privacyPolicyContactEmail":"privacy@example.com"}' \
  | "${compose[@]}" exec -T api curl -fsS -H 'Content-Type: application/json' \
      -H "X-Privacy-Policy-Version: $privacy_version" \
      --data-binary @- http://127.0.0.1:8080/api/auth/register \
  | jq -e 'any(.user.roles[]; .name == "admin")'

"${compose[@]}" stop api
"${compose[@]}" run --rm --no-deps -T --entrypoint esketit-db api backup > "$test_dir/backup.sqlite"
"${compose[@]}" run --rm --no-deps -T --entrypoint esketit-db api restore < "$test_dir/backup.sqlite"
"${compose[@]}" up -d --wait --wait-timeout 60 api
"${compose[@]}" up -d caddy
for ((attempt=1; attempt<=10; attempt++)); do
  if "${compose[@]}" cp caddy:/data/caddy/pki/authorities/local/root.crt "$test_dir/root.crt" 2>/dev/null; then
    break
  fi
  sleep 1
done
test -s "$test_dir/root.crt"

https=(curl --noproxy '*' --cacert "$test_dir/root.crt" --max-time 5
       --resolve music.example.com:18443:127.0.0.1)
health=$("${https[@]}" -fsS --retry 10 --retry-all-errors --retry-delay 1 "$ESKETIT_PUBLIC_URL/healthz")
test "$health" = '{"status":"ok"}'
"${https[@]}" -fsS "$ESKETIT_PUBLIC_URL/privacy-policy" | grep -q 'href="mailto:privacy@example.com"'
code=$("${https[@]}" -sS -o /dev/null -w '%{http_code}' "$ESKETIT_PUBLIC_URL/api/tracks")
test "$code" = 428
"${https[@]}" -fsS -H "X-Privacy-Policy-Version: $privacy_version" "$ESKETIT_PUBLIC_URL/api/tracks" | jq -e 'type == "object"'
code=$("${https[@]}" -sS -o /dev/null -w '%{http_code}' "$ESKETIT_PUBLIC_URL/api/agent-internal/users/1")
test "$code" = 404

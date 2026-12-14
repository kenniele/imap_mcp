#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 ]]; then
  echo 'usage: release.sh DEPLOY_ROOT IMAGE|--rollback' >&2
  exit 1
fi
deploy_root=$(cd "$1" && pwd -P)
request=$2
test -f "$deploy_root/.env"
exec 9>"$deploy_root/.deploy.lock"
flock -w 120 9

base=(docker compose --project-name imap_mcp --project-directory "$deploy_root"
  --env-file "$deploy_root/.env")
current="$deploy_root/deploy/current"
previous="$deploy_root/deploy/previous"
releases="$deploy_root/deploy/releases"
digest_pattern='^ghcr\.io/kenniele/imap_mcp@sha256:[a-f0-9]{64}$'

# Select a single local image and Compose file for every operation. Docker may
# report several RepoDigests for the same image, including other manifests.
select_app() {
  local ref=$1 file="$release_dir/docker-compose.prod.yml"
  if [[ ! "$ref" =~ $digest_pattern || ! -f "$file" || -L "$file" ]] ||
     ! image_id=$(docker image inspect "$ref" --format '{{.Id}}') ||
     [[ ! "$image_id" =~ ^sha256:[a-f0-9]{64}$ ]]; then
    echo 'Invalid release metadata or missing local IMAP image.' >&2
    exit 1
  fi
  export MCP_IMAGE="$ref"
  compose=("${base[@]}" -f "$file")
  "${compose[@]}" config --format json | python3 -E -c \
    'import json,sys; sys.exit(json.load(sys.stdin)["services"]["mail-mcp"]["image"] != sys.argv[1])' "$ref"
}

select_local_release() {
  local link=$1 ref
  if [[ ! -L "$link" || ! -d "$link" ]] || ! release_dir=$(readlink -f "$link") ||
     [[ "${release_dir%/*}" != "$releases" || ! -f "$release_dir/image.digest" || -L "$release_dir/image.digest" ]]; then
    echo "Missing or invalid local release: $link" >&2
    exit 1
  fi
  ref=$(cat "$release_dir/image.digest")
  select_app "$ref"
}

# Snapshot the restoration target while holding the same lock as publication.
current_dir=""
if [[ -L "$current" || -e "$current" || "$request" == --rollback ]]; then
  select_local_release "$current"
  current_dir=$release_dir
  current_image=$MCP_IMAGE
  current_id=$image_id
fi

if [[ "$request" == --rollback ]]; then
  select_local_release "$previous"
  if [[ "$release_dir" == "$current_dir" ]]; then
    echo 'Previous release is already current.' >&2
    exit 1
  fi
else
  release_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
  if [[ "${release_dir%/*}" != "$releases" ||
        ! "$request" =~ ^ghcr\.io/kenniele/imap_mcp(:[a-f0-9]{40}|@sha256:[a-f0-9]{64})$ ]]; then
    echo 'Expected a local IMAP bundle and a commit SHA tag or content digest.' >&2
    exit 1
  fi
  docker pull "$request" >/dev/null
  ref=$request
  if [[ "$request" != *@* ]]; then
    ref=$(docker image inspect "$request" --format '{{range .RepoDigests}}{{println .}}{{end}}' |
      awk '/^ghcr\.io\/kenniele\/imap_mcp@sha256:/ {print}')
  fi
  select_app "$ref"
  "${compose[@]}" pull postgres
  "${compose[@]}" run --rm --no-deps -T mail-mcp check-config </dev/null
  "${compose[@]}" up -d --wait --wait-timeout 60 postgres
  "${compose[@]}" run --rm --no-deps -T mail-mcp migrate </dev/null
fi

# The rollback calls this in an if condition, so propagate failures explicitly.
verify_app() {
  local host_port public_url issuer host local_status status
  host_port=$("${compose[@]}" config --format json | python3 -c \
    'import json,sys; print(json.load(sys.stdin)["services"]["mail-mcp"]["ports"][0]["published"])') || return 1
  if ! curl -fsS --retry 15 --retry-connrefused --retry-delay 2 --max-time 5 \
    "http://127.0.0.1:$host_port/ready" >/dev/null; then
    echo 'MCP readiness failed' >&2
    return 1
  fi

  public_url=$("${compose[@]}" config --format json | python3 -c \
    'import json,sys; print(json.load(sys.stdin)["services"]["mail-mcp"]["environment"]["MCP_PUBLIC_URL"])') || return 1
  issuer=${public_url%/mcp}
  host=$(python3 -E -c 'import sys,urllib.parse;u=urllib.parse.urlparse(sys.argv[1]);assert u.scheme=="https" and u.hostname;print(u.hostname)' "$issuer") || return 1
  # Verify this server's Caddy as well as the public origin.
  curl -fsS --resolve "$host:443:127.0.0.1" --max-time 15 "$issuer/.well-known/oauth-authorization-server" >/dev/null || return 1
  local_status=$(curl -sS --resolve "$host:443:127.0.0.1" --max-time 15 -o /dev/null -w '%{http_code}' "$public_url") || return 1
  [[ "$local_status" == 401 ]] || return 1
  curl -fsS --proto '=https' --retry 5 --retry-delay 2 --max-time 15 \
    "$issuer/.well-known/oauth-authorization-server" | python3 -E -c \
    'import json,sys; m=json.load(sys.stdin); assert m["issuer"] == sys.argv[1] and "S256" in m["code_challenge_methods_supported"]' "$issuer" || return 1
  curl -fsS --proto '=https' --max-time 15 \
    "$issuer/.well-known/oauth-protected-resource/mcp" | python3 -E -c \
    'import json,sys; m=json.load(sys.stdin); assert m["resource"] == sys.argv[1] and "mail.read" in m["scopes_supported"]' "$public_url" || return 1
  status=$(curl -sS --proto '=https' --max-time 15 -o /dev/null -w '%{http_code}' "$public_url") || return 1
  if [[ "$status" != 401 ]]; then
    echo "Expected public MCP to require OAuth (401), got $status" >&2
    return 1
  fi
}

start_app() {
  local expected=$1 container_id running_id
  "${compose[@]}" up -d --no-deps --no-build --pull never mail-mcp || return 1
  container_id=$("${compose[@]}" ps -q mail-mcp) || return 1
  [[ -n "$container_id" ]] || return 1
  running_id=$(docker inspect --format '{{.Image}}' "$container_id") || return 1
  [[ "$running_id" == "$expected" ]] || return 1
  verify_app
}

rollback() {
  local result=$?
  trap - EXIT INT TERM
  trap '' HUP PIPE
  # On disconnect even a diagnostic on stderr can kill the recovery shell.
  if (( result == 129 )); then
    umask 077
    exec </dev/null >>"$release_dir/rollback.log" 2>&1 || exec </dev/null >/dev/null 2>&1
  fi
  echo 'Release failed. Database migrations are retained.' >&2 || true
  if [[ -z "$current_dir" ]]; then
    echo 'No previous release available. Manual recovery required.' >&2
  else
    export MCP_IMAGE="$current_image"
    compose=("${base[@]}" -f "$current_dir/docker-compose.prod.yml")
    if start_app "$current_id"; then
      echo "Previous application restored and verified: $MCP_IMAGE" >&2
    else
      echo 'Application rollback failed or could not be verified. Manual recovery required.' >&2
    fi
  fi
  exit "$result"
}

# Changing the app can fail after Compose has removed the running container.
trap rollback EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
start_app "$image_id"

# Do not roll back a verified app between publishing its metadata and disarming
# the EXIT trap. A failed write still triggers rollback.
trap '' INT TERM HUP
if [[ "$request" != --rollback ]]; then
  printf '%s\n' "$MCP_IMAGE" > "$release_dir/.image.digest.next"
  mv -f "$release_dir/.image.digest.next" "$release_dir/image.digest"
fi
if [[ "$current_dir" != "$release_dir" ]]; then
  if [[ -n "$current_dir" ]]; then
    ln -sfn "$current_dir" "$previous"
  fi
  if ! ln -sfn "$release_dir" "$current"; then
    if [[ "$request" == --rollback ]]; then
      ln -sfn "$release_dir" "$previous"
    fi
    exit 1
  fi
fi
trap - EXIT INT TERM HUP
echo "MCP deployment ready: $MCP_IMAGE"

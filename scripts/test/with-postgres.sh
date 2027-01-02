#!/usr/bin/env bash
# Runs a command with CONSIZE_TEST_DATABASE_URL set to a new, disposable
# PostgreSQL, and removes it afterwards. A database that is already named in
# that variable is used as it is. If the database does not start, the command
# is not run and this fails.
set -euo pipefail
[[ $# -gt 0 ]] || { echo 'Usage: scripts/test/with-postgres.sh COMMAND [ARGUMENT...]' >&2; exit 2; }
if [[ -n "${CONSIZE_TEST_DATABASE_URL:-}" ]]; then
  exec "$@"
fi
# The same image as internal/store/postgres_integration_test.go.
image='postgres:17.6-alpine@sha256:ef257d85f76e48da1c64832459b59fcaba1a4dac97bf5d7450c77753542eee94'
command -v docker >/dev/null || { echo 'Docker is needed to start PostgreSQL' >&2; exit 1; }
name="consize-test-postgres-$$-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
secret="$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
cleanup() {
  result=$?
  trap - EXIT INT TERM
  docker rm -f "$name" >/dev/null 2>&1 || echo "Remove the container $name by hand" >&2
  exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
# The data is thrown away, so waiting for the disk would only cost time.
docker run -d --rm --name "$name" -e POSTGRES_PASSWORD="$secret" -p 127.0.0.1::5432 "$image" \
  -c max_connections=400 -c fsync=off -c synchronous_commit=off -c full_page_writes=off >/dev/null
address="$(docker port "$name" 5432/tcp | head -n 1)"
ready=false
for _ in $(seq 1 120); do
  # Over TCP, because the image first starts a server that listens only on a socket.
  if docker exec "$name" pg_isready -q -h 127.0.0.1 -U postgres; then ready=true; break; fi
  sleep 0.5
done
[[ "$ready" == true ]] || { echo 'PostgreSQL did not become ready' >&2; docker logs "$name" >&2 || :; exit 1; }
export CONSIZE_TEST_DATABASE_URL="postgres://postgres:${secret}@${address}/postgres?sslmode=disable"
"$@"

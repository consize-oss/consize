#!/usr/bin/env bash
# Runs the access journeys against the built command and a new PostgreSQL.
# See docs/engineering/access-tests.md. Arguments go to go test.
set -euo pipefail
cd "$(dirname "$0")/../.."
command -v go >/dev/null || { echo 'Go is required' >&2; exit 1; }
exec scripts/test/with-postgres.sh env CI=true go test -mod=readonly -count=1 "$@" ./test/access

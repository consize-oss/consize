#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
# Tests that need PostgreSQL get one, and fail in CI without it.
if [[ -z "${CONSIZE_TEST_DATABASE_URL:-}" ]]; then
  exec scripts/test/with-postgres.sh scripts/ci/backend.sh
fi
scripts/ci/check-go-format.sh
go vet ./...
go test -mod=readonly -count=1 ./...
go test -mod=readonly -race -count=1 ./...

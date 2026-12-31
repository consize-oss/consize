#!/usr/bin/env bash
# Build one plugin's release assets and its signed catalog.
#
#   PLUGIN=prometheus-metrics TAG=plugin-prometheus-metrics-v0.3.0-alpha \
#   BASE_URL=https://github.com/OWNER/REPO/releases/download/TAG \
#   SIGNING_KEY_FILE=publisher.key OUT=dist/plugin scripts/release/plugin-release.sh
#
# Optional: PLATFORMS, VALID_DAYS, NOTES, REVOCATIONS (JSON array file).
set -euo pipefail

: "${PLUGIN:?}" "${TAG:?}" "${BASE_URL:?}" "${SIGNING_KEY_FILE:?}" "${OUT:?}"
PLATFORMS="${PLATFORMS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64}"
VALID_DAYS="${VALID_DAYS:-90}"
NOTES="${NOTES:-}"

cd "$(dirname "$0")/../.."
[[ "$PLUGIN" =~ ^[a-z0-9-]+$ && -d "cmd/plugins/$PLUGIN" ]] || { echo "unknown plugin: $PLUGIN" >&2; exit 1; }
[[ ! -e "$OUT" ]] || { echo "output directory already exists: $OUT" >&2; exit 1; }
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

go build -o "$work/pluginctl" ./cmd/pluginctl
go run "./cmd/plugins/$PLUGIN" -manifest >"$work/manifest.json"
version="$(jq -r .version "$work/manifest.json")"
[[ "$TAG" == "plugin-$PLUGIN-v$version" ]] || { echo "tag $TAG does not match manifest version $version" >&2; exit 1; }

releases=()
for platform in $PLATFORMS; do
  os="${platform%/*}" arch="${platform#*/}"
  asset="${PLUGIN}_${version}_${os}_${arch}"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -buildvcs=false -ldflags=-buildid= -o "$OUT/$asset" "./cmd/plugins/$PLUGIN"
  "$work/pluginctl" artifact --binary "$OUT/$asset" --manifest "$work/manifest.json" \
    --url "$BASE_URL/$asset" --os "$os" --arch "$arch" >"$work/$asset.json"
  releases+=("$work/$asset.json")
  # Module inventory of the exact binary.
  go version -m "$OUT/$asset" | sed "s|^$OUT/||" >"$OUT/$asset.modules.txt"
done

cp "$work/manifest.json" "$OUT/manifest.json"
cp LICENSE "$OUT/LICENSE"

revocations='[]'
[[ -z "${REVOCATIONS:-}" ]] || revocations="$(cat "$REVOCATIONS")"
jq -s --arg notes "$NOTES" --argjson revoked "$revocations" --argjson days "$VALID_DAYS" \
  '{protocol: 1, expires_at: (now + $days * 86400 | floor | todate), releases: map(. + {notes: $notes}), revoked: $revoked}' \
  "${releases[@]}" >"$work/catalog.json"
"$work/pluginctl" sign --input "$work/catalog.json" --private-key "$SIGNING_KEY_FILE" --out "$OUT/catalog.signed.json"

if command -v sha256sum >/dev/null; then sum=(sha256sum); else sum=(shasum -a 256); fi
(cd "$OUT" && "${sum[@]}" -- * >"$work/SHA256SUMS" && mv "$work/SHA256SUMS" SHA256SUMS)

#!/usr/bin/env bash
set -euo pipefail

root="$(git rev-parse --show-toplevel)"
runner="$root/scripts/security/run-gitleaks.sh"
config="$root/.gitleaks.toml"
temp="$(mktemp -d)"
trap 'rm -rf "$temp" "$temp-broken" "$temp-shallow"' EXIT

git -C "$temp" init -q
git -C "$temp" config user.name "Consize Security Test"
git -C "$temp" config user.email "security-test@invalid.example"
cp "$config" "$temp/.gitleaks.toml"
mkdir -p "$temp/config"
printf 'TOKEN=replace-me\n' > "$temp/config/example.env"
git -C "$temp" add .
git -C "$temp" commit -qm "clean base"
base="$(git -C "$temp" rev-parse HEAD)"

synthetic_prefix="CONSIZE_TEST_"
synthetic_value="${synthetic_prefix}TOKEN_1234567890ABCDEFGHIJKLMN"
printf 'TOKEN=%s\n' "$synthetic_value" > "$temp/config/temporary.env"
git -C "$temp" add config/temporary.env
git -C "$temp" commit -qm "add disposable synthetic token"
secret_commit="$(git -C "$temp" rev-parse HEAD)"

(
  cd "$temp"
  SCAN_CONTEXT=pull_request GITLEAKS_BIN="${GITLEAKS_BIN:-gitleaks}" \
    "$runner" snapshot "$temp/active-snapshot.json" "" "$secret_commit"
)
grep -q '"path": "config/temporary.env"' "$temp/active-snapshot.json"
if grep -q 'CONSIZE_TEST_TOKEN_' "$temp/active-snapshot.json"; then
  echo "Snapshot report exposed the synthetic token." >&2
  exit 1
fi

git -C "$temp" rm -q config/temporary.env
git -C "$temp" commit -qm "remove disposable synthetic token"

(
  cd "$temp"
  SCAN_CONTEXT=pull_request GITLEAKS_BIN="${GITLEAKS_BIN:-gitleaks}" \
    "$runner" range "$temp/report.json" "$base"
)

grep -q 'consize-disposable-test-token' "$temp/report.json"
grep -q "${secret_commit:0:12}" "$temp/report.json"
if grep -q 'CONSIZE_TEST_TOKEN_' "$temp/report.json"; then
  echo "Normalized report exposed the synthetic token." >&2
  exit 1
fi

(
  cd "$temp"
  SCAN_CONTEXT=pull_request GITLEAKS_BIN="${GITLEAKS_BIN:-gitleaks}" \
    "$runner" snapshot "$temp/snapshot.json"
)
grep -q '"findings": \[\]' "$temp/snapshot.json"

if (cd "$temp" && GITLEAKS_BIN="${GITLEAKS_BIN:-gitleaks}" "$runner" range "$temp/invalid.json" deadbeef 2>/dev/null); then
  echo "Invalid comparison base unexpectedly passed." >&2
  exit 1
fi

# A shallow clone cannot establish the complete introduced commit range.
git clone -q --depth 1 "file://$temp" "$temp-shallow"
cp "$config" "$temp-shallow/.gitleaks.toml"
if (cd "$temp-shallow" && GITLEAKS_BIN="${GITLEAKS_BIN:-gitleaks}" "$runner" range "$temp/shallow.json" "$base" 2>/dev/null); then
  echo "Shallow history unexpectedly passed." >&2
  exit 1
fi
rm -rf "$temp-shallow"

# A scanner that fails must never produce a passing report.
stub="$temp/stub-gitleaks"
rejects() { # description, stub body
  printf '#!/usr/bin/env bash\nfor a in "$@"; do [[ "${prev:-}" == --report-path ]] && out="$a"; prev="$a"; done\n%s\n' "$2" > "$stub"
  chmod +x "$stub"
  if (cd "$temp" && GITLEAKS_BIN="$stub" "$runner" snapshot "$temp/stub.json" >/dev/null 2>&1); then
    echo "Scanner failure passed: $1" >&2
    exit 1
  fi
}
rejects "unexpected exit status" 'exit 2'
rejects "killed" 'kill -9 $$'
rejects "no report" 'exit 0'
rejects "failure without findings" 'echo "[]" > "$out"; exit 1'
rejects "logged error" 'echo "[]" > "$out"; echo "1:00AM ERR [git] fatal: boom" >&2; exit 0'
rejects "partial scan" 'echo "[]" > "$out"; echo "1:00AM WRN partial scan completed" >&2; exit 0'
rejects "null report" 'echo null > "$out"; exit 0'
rejects "trailing output" 'echo "[] panic: boom" > "$out"; exit 0'

# The real scanner exits cleanly when Git cannot read a commit's content.
# Copy the loose objects so that one of them can be removed.
cp -R "$temp" "$temp-broken"
blob="$(git -C "$temp-broken" rev-parse "${secret_commit}:config/temporary.env")"
rm "$temp-broken/.git/objects/${blob:0:2}/${blob:2}"
if (cd "$temp-broken" && GITLEAKS_BIN="${GITLEAKS_BIN:-gitleaks}" "$runner" history "$temp-broken.json" >/dev/null 2>&1); then
  echo "Unreadable history unexpectedly passed." >&2
  exit 1
fi

echo "Gitleaks regression checks passed."

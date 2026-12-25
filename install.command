#!/usr/bin/env bash
set -euo pipefail

repo="DiracSea12/formal-gates"
tag="${FORMAL_GATES_VERSION:-}"
host="claude"
scope="global"
project=""
force=false
upgrade_runs=false
skip_hooks=false

usage() {
  cat <<'EOF'
Usage: install.command [--version vX.Y.Z] [--host HOST] [--scope global|project] [--project PATH] [--force] [--upgrade-runs] [--skip-hooks]

HOST is validated by the downloaded native CLI; run `formal-gates install --help` for the current registry-derived names.

Downloads the release source snapshot and the matching native binary for the current platform,
assembles a local package copy, and runs formal-gates install against the selected target host.
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --version) tag="$2"; shift 2 ;;
    --host) host="$2"; shift 2 ;;
    --scope) scope="$2"; shift 2 ;;
    --project) project="$2"; shift 2 ;;
    --force) force=true; shift ;;
    --upgrade-runs) upgrade_runs=true; shift ;;
    --skip-hooks) skip_hooks=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 1 ;;
  esac
done

if [ -z "$tag" ]; then
  echo "Specify a release with --version or FORMAL_GATES_VERSION before downloading" >&2
  exit 1
fi

os="$(uname -s)"
arch="$(uname -m)"
case "$os" in
  Darwin) os="macos" ;;
  Linux) os="linux" ;;
  *) echo "unsupported OS: $os" >&2; exit 1 ;;
esac
case "$arch" in
  arm64|aarch64) arch="arm64" ;;
  x86_64|amd64) arch="amd64" ;;
  *) echo "unsupported architecture: $arch" >&2; exit 1 ;;
esac

suffix="${os}-${arch}"
case "$suffix" in
  macos-arm64|macos-amd64|linux-amd64) ;;
  *) echo "unsupported release platform: $suffix" >&2; exit 1 ;;
esac
binary="formal-gates-${suffix}"
canary="portable-canary-${suffix}.json"
checksums="SHA256SUMS-${suffix}.txt"

tmp="$(mktemp -d)"
staged_launcher=false
pending_upgrade=false
cleanup() {
  if [ "$staged_launcher" = true ]; then
    rm -f "$binary_target"
  fi
  if [ "$pending_upgrade" = true ]; then
    rm -f "$tmp/install.out"
  else
    rm -rf "$tmp"
  fi
}
trap cleanup EXIT

curl -fsSL "https://api.github.com/repos/${repo}/zipball/${tag}" -o "$tmp/source.zip"
curl -fsSL "https://github.com/${repo}/releases/download/${tag}/${binary}" -o "$tmp/${binary}"
curl -fsSL "https://github.com/${repo}/releases/download/${tag}/${canary}" -o "$tmp/${canary}"
curl -fsSL "https://github.com/${repo}/releases/download/${tag}/${checksums}" -o "$tmp/${checksums}"

unzip -q "$tmp/source.zip" -d "$tmp/source"
source_root="$(find "$tmp/source" -mindepth 1 -maxdepth 1 -type d | head -n 1)"
if [ -z "$source_root" ]; then
  echo "failed to unpack source zip" >&2
  exit 1
fi

(
  cd "$tmp"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -c "$checksums"
  else
    shasum -a 256 -c "$checksums"
  fi
)

mkdir -p "$source_root/bin"
candidate="$source_root/bin/formal-gates"
cp "$tmp/${binary}" "$candidate"
chmod +x "$candidate"
rm -f "$tmp/source.zip" "$tmp/$binary" "$tmp/$canary" "$tmp/$checksums"

home="${HOME:-$(python3 - <<'PY'
import pathlib
print(pathlib.Path.home())
PY
)}"
install_root="$home/.formal-gates/releases/${tag#v}-${suffix}"
target_args=(--host "$host" --scope "$scope")
if [ -n "$project" ]; then
  target_args+=(--project "$project")
fi
if ! binary_target="$("$candidate" install --print-launcher "${target_args[@]}")" || [ -z "$binary_target" ]; then
  echo "release $tag did not resolve the stable launcher for this installer" >&2
  exit 1
fi
# Native install owns launcher replacement in its journal. The script stages
# a verified binary only at an empty stable path for the first installation.
mkdir -p "$(dirname "$binary_target")"
if [ -e "$binary_target" ]; then
  if [ ! -x "$binary_target" ]; then
    echo "stable launcher exists but is not executable: $binary_target" >&2
    exit 1
  fi
  if [ "$force" != true ] && ! cmp -s "$candidate" "$binary_target"; then
    echo "stable launcher differs from the verified release; re-run with --force to upgrade" >&2
    exit 1
  fi
else
  cp "$candidate" "$binary_target"
  chmod +x "$binary_target"
  staged_launcher=true
fi
cmd=("$binary_target" install --source "$source_root" --release-root "$install_root" --binary-target "$binary_target" "${target_args[@]}")
if [ "$force" = true ]; then
  cmd+=(--force)
fi
if [ "$skip_hooks" = true ]; then
  cmd+=(--skip-hooks)
fi
if [ "$upgrade_runs" = true ]; then
  cmd+=(--upgrade-runs)
fi
if [ "$force" = true ] && [ "$staged_launcher" = false ]; then
  # The verified release binary owns its embedded host payload. Its native
  # transaction snapshots the existing launcher before any replacement.
  cmd[0]="$candidate"
fi
if [ "$upgrade_runs" = true ]; then
  "${cmd[@]}" | tee "$tmp/install.out"
  # The CLI returns this top-level field only for an unconsumed upgrade candidate.
  if grep -Eq '^  "installationCandidate": [1-9][0-9]*,?$' "$tmp/install.out"; then
    pending_upgrade=true
    exit 0
  fi
else
  "${cmd[@]}"
fi
staged_launcher=false

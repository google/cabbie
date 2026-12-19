#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Generates THIRD_PARTY_LICENSES, the licence notices shipped with cabbie.exe
# in release builds, from the dependencies linked into cabbie.exe.
#
# Usage: TARGET_GOARCH=amd64|arm64 ./update_third_party_licenses.sh [output_dir]
#
# go-licenses keeps one licence file per library. Some modules also carry extra
# notices for code they bundle, so every module-root LICENSE-* and NOTICE* file
# of a linked module is copied as well, except LICENSE-LOGO files, which cover
# logo artwork that is not part of the binary.
set -euo pipefail

# cabbie.exe is a Windows binary, and Windows build tags select its
# dependencies. GOARCH matters too: some modules keep per-architecture licence
# copies.
target_goos=windows
target_goarch="${TARGET_GOARCH:-amd64}"
case "$target_goarch" in
  amd64 | arm64) ;;
  *)
    echo "TARGET_GOARCH must be amd64 or arm64, not '$target_goarch'" >&2
    exit 2
    ;;
esac
go_licenses_version=v2.0.1

if [[ $# -gt 1 || "${1:-}" == -* ]]; then
  echo "Usage: $0 [output_dir]" >&2
  exit 2
fi
repo_root="$(cd "$(dirname "$0")" && pwd)"
out="${1:-"$repo_root/THIRD_PARTY_LICENSES"}"
if [[ "$out" != /* ]]; then
  out="$PWD/$out"
fi
out_parent="$(dirname "$out")"
mkdir -p "$out_parent"
cd "$repo_root"

tmp="$(mktemp -d)"
# Stage the new tree next to the output so the final rename stays on one file
# system.
stage="$(mktemp -d "$out_parent/.third_party_licenses.XXXXXX")"
# go-licenses output and files copied from the Go module cache are read-only;
# make them writable so the temporary directories can be removed.
cleanup() {
  chmod -R u+w "$tmp" "$stage" 2>/dev/null || true
  rm -rf "$tmp" "$stage"
}
trap cleanup EXIT

# Keep the caller's workspace or flags from affecting any go command below.
export GOWORK=off GOFLAGS=

# Build go-licenses for this host, whatever GOOS/GOARCH the caller set. The
# target only applies when it runs, where it selects the dependency graph.
GOOS="$(go env GOHOSTOS)" GOARCH="$(go env GOHOSTARCH)" GOBIN="$tmp/bin" \
  go install "github.com/google/go-licenses/v2@$go_licenses_version"

# go-licenses fails on missing or unclassifiable licences. Its log is shown
# only on failure, or always when VERBOSE is set. Cabbie's own licence is left
# out because release builds ship it as LICENSE.txt.
licenses="$stage/licenses"
if ! GOOS="$target_goos" GOARCH="$target_goarch" "$tmp/bin/go-licenses" save . \
  --ignore github.com/google/cabbie \
  --save_path="$licenses" 2>"$tmp/go-licenses.log"; then
  cat "$tmp/go-licenses.log" >&2
  exit 1
fi
if [[ -n "${VERBOSE:-}" ]]; then
  cat "$tmp/go-licenses.log" >&2
fi

GOOS="$target_goos" GOARCH="$target_goarch" go list -deps \
  -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' . |
  sort -u |
  while read -r mod dir; do
    # Standard-library and main-module packages print an empty line.
    [[ -n "$mod" && -n "$dir" ]] || continue
    for f in "$dir"/LICENSE-* "$dir"/NOTICE*; do
      [[ -f "$f" ]] || continue
      [[ "$(basename "$f")" == LICENSE-LOGO ]] && continue
      dst="$licenses/$mod/$(basename "$f")"
      # Keep go-licenses' copy if it already saved this file.
      [[ -e "$dst" ]] && continue
      mkdir -p "$(dirname "$dst")"
      cp "$f" "$dst"
    done
  done

# Use the same modes for every entry, whatever the module cache used.
chmod -R u+w "$licenses"
find "$licenses" -type d -exec chmod 755 {} +
find "$licenses" -type f -exec chmod 644 {} +
rm -rf "$out"
mv "$licenses" "$out"

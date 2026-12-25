#!/usr/bin/env sh
set -eu
OUT="${1:-/tmp/forge-hello-repo}"
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
rm -rf "$OUT"
mkdir -p "$OUT"
cp "$SCRIPT_DIR"/repo/*.py "$OUT"/
git -C "$OUT" init -q
git -C "$OUT" -c user.name=forge -c user.email=forge@local add -A
git -C "$OUT" -c user.name=forge -c user.email=forge@local commit -q --no-gpg-sign -m "initial stub"
echo "Initialized runnable example repo at $OUT"

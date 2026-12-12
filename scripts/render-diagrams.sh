#!/usr/bin/env bash
# Regenerates the pictures in docs/images.
#
#   bash scripts/render-diagrams.sh /path/to/clones   # or: make diagrams CLONES=/path/to/clones
#
# Every picture has a .dot source next to it, and the .svg is drawn from it, so
# the docs never depend on a viewer that renders Mermaid (GitHub's mobile app
# does not). Hand-written sources (architecture.dot, model-pass.dot) are only
# redrawn. The others are written by `crossdep graph --format dot` from scans of
# the clones below, pinned to the commits in .github/workflows/real-data.yml,
# with Graphify output built in each clone for the two-tier picture.
# Without a clones folder, only the .svg files are redrawn from the .dot files.
#
# Needs: Go and Graphviz (dot).
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
out=$root/docs/images
clones=${1:-}

if [ -n "$clones" ]; then
  tmp=$(mktemp -d)
  (cd "$root" && go build -o "$tmp/crossdep" ./cmd/crossdep)
  for r in microservices-demo robot-shop opentelemetry-demo; do
    "$tmp/crossdep" scan "$clones/$r" --db "$tmp/$r.db" >/dev/null
  done
  g() { "$tmp/crossdep" graph --db "$tmp/$1.db" --format dot "${@:3}" > "$out/$2.dot"; }
  g robot-shop robot-shop
  g opentelemetry-demo opentelemetry-demo
  g microservices-demo microservices-demo
  g microservices-demo checkout-services --service checkoutservice
  g microservices-demo two-tier-checkout --code --service checkoutservice
fi

for src in "$out"/*.dot; do
  dot -Tsvg -o "${src%.dot}.svg" "$src"
done
echo "wrote $out"

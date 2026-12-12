#!/usr/bin/env bash
# Regenerates the pictures in docs/images from real scans.
# Run: bash scripts/render-diagrams.sh /path/to/clones
# Needs: Graphviz (dot) and clones of the repos below, pinned to the commits
# in testdata/real/*.yaml. Usage: scripts/render-diagrams.sh /path/to/clones
set -euo pipefail
clones=${1:?folder holding microservices-demo, robot-shop, opentelemetry-demo}
out=$(cd "$(dirname "$0")/.." && pwd)/docs/images
tmp=$(mktemp -d)
go build -o "$tmp/crossdep" ./cmd/crossdep
for r in microservices-demo robot-shop opentelemetry-demo; do
  "$tmp/crossdep" scan "$clones/$r" --db "$tmp/$r.db" >/dev/null
done
render() { dot -Tsvg -o "$out/$1.svg"; }
"$tmp/crossdep" graph --db "$tmp/robot-shop.db" --format dot | render robot-shop
"$tmp/crossdep" graph --db "$tmp/opentelemetry-demo.db" --format dot | render opentelemetry-demo
"$tmp/crossdep" graph --db "$tmp/microservices-demo.db" --format dot | render microservices-demo
"$tmp/crossdep" graph --db "$tmp/microservices-demo.db" --format dot --code --service checkoutservice | render two-tier-checkout
dot -Tsvg -o "$out/architecture.svg" "$out/architecture.dot"
echo "wrote $out"

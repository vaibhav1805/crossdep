#!/usr/bin/env bash
# Fails when the docs would render badly on GitHub:
#   - a ```mermaid block (GitHub's mobile app shows it as raw text),
#   - a relative image or link in a .md file that points at a missing file,
#   - a docs/images/*.dot source without its .svg.
# Run: bash scripts/check-docs.sh   (or: make docs-check)
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
fail=0
mds=$(git ls-files '*.md')

if grep -n '^```mermaid' $mds; then
  echo "error: Mermaid blocks above; draw them as .dot in docs/images and embed the .svg" >&2
  fail=1
fi

for md in $mds; do
  dir=$(dirname "$md")
  # ](target) and src="target", skipping URLs, anchors and mailto.
  grep -oE '\]\([^)#[:space:]]+|src="[^"#]+' "$md" | sed -E 's/^\]\(//; s/^src="//' |
  while read -r target; do
    case "$target" in http://*|https://*|mailto:*) continue ;; esac
    if [ ! -e "$dir/$target" ]; then
      echo "error: $md links to missing $target" >&2
      echo x
    fi
  done | grep -q x && fail=1
done

for src in docs/images/*.dot; do
  [ -e "${src%.dot}.svg" ] || { echo "error: $src has no .svg; run make diagrams" >&2; fail=1; }
done

exit $fail

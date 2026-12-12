# Common tasks. CI runs `make check`; the real-data workflow also runs
# `make diagrams-check` to catch pictures that no longer match a scan.

CLONES ?=

.PHONY: test check docs-check diagrams diagrams-check

test:
	go test ./...

check: test docs-check
	go vet ./...
	test -z "$$(gofmt -l .)"

docs-check:
	bash scripts/check-docs.sh

# Redraw docs/images. With CLONES=/path/to/clones the generated .dot sources are
# rewritten from fresh scans first.
diagrams:
	bash scripts/render-diagrams.sh $(CLONES)

# Fails if a fresh scan of the clones would change a generated graph.
diagrams-check: diagrams
	git diff --exit-code -- 'docs/images/*.dot' || { \
	  echo "::error::docs/images is out of date; run: make diagrams CLONES=/path/to/clones"; exit 1; }

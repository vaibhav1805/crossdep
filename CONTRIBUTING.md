# Contributing to crossdep

Thanks for helping. crossdep finds dependencies between services and keeps the
evidence for each one, so the bar for a change is simple: every new edge must
point at the file and line that justifies it, and nothing may read secrets or
write to the repos it scans.

## Ways to help

- **Report a wrong or missing edge.** Open a [bug report](.github/ISSUE_TEMPLATE/bug_report.md)
  with the repo (or a small reproduction), the command you ran and the edge you
  expected. `crossdep edge FROM TO` shows the evidence behind an edge you think is wrong.
- **Add a reader** for a format crossdep doesn't understand yet. See
  [docs/concepts.md](docs/concepts.md) for how readers, evidence kinds and
  confidence fit together; `internal/readers/grpcstubs.go` is a recent, self-contained example.
- **Add a real-world truth file.** `testdata/real/*.yaml` lists the dependencies a
  public project documents, pinned to a commit. More projects make the accuracy
  numbers in [docs/accuracy.md](docs/accuracy.md) more trustworthy.
- **Improve the docs.** Plain fixes to wording or examples are always welcome.

## Set up

You need Go 1.26 or later. Graphviz (`dot`) is only needed to redraw the pictures.

```sh
git clone https://github.com/vaibhav1805/crossdep
cd crossdep
make check      # go test, go vet, gofmt and the docs check
go run ./cmd/crossdep scan testdata/shop --db /tmp/shop.db
```

crossdep is pure Go (the SQLite driver is `modernc.org/sqlite`), so
`CGO_ENABLED=0` builds work on every platform.

## Tests

- **Mock data**, on every push and pull request: `go test ./...`. Readers are
  tested on small generated repos, and the CLI and MCP server end to end on
  `testdata/shop`. That fixture holds a planted `.env` and a Kubernetes Secret;
  tests check that neither ever reaches the database, so keep that guarantee.
- **Real data**, on pull requests, pushes to main and weekly: the
  [real-data workflow](.github/workflows/real-data.yml) clones five public
  multi-service repos at pinned commits and checks each truth file. To run it
  locally, clone those repos at the commits listed in the workflow, point
  `CROSSDEP_REAL_MICROSERVICES_DEMO`, `CROSSDEP_REAL_OTEL_DEMO`,
  `CROSSDEP_REAL_ROBOT_SHOP`, `CROSSDEP_REAL_PETCLINIC` and
  `CROSSDEP_REAL_TRAIN_TICKET` at them, and run `go test -run Real ./cmd/crossdep/`.
  A test without its clone is skipped.
- **Model pass**: tests use a fake model, so no API key is needed. Never commit a
  key, a real model name in examples (use `<model id>`), or recorded model output
  that came from private code.

A change to a reader should come with a test that shows the edge it finds and
one that shows a near miss it must not report.

## Pictures in the docs

Every picture in `docs/images` is an SVG drawn from a `.dot` file beside it.
Don't use Mermaid blocks in Markdown: GitHub's mobile app shows them as raw
text, and `make docs-check` fails on them. To redraw:

```sh
make diagrams                       # redraw the SVGs from the .dot files
make diagrams CLONES=/path/to/clones   # rescan the real repos first
```

The real-data workflow fails when a fresh scan would change a generated graph,
so a change that moves edges should include the redrawn pictures.

## Commit messages and releases

Releases are automatic. On every push to `main`, the
[release workflow](.github/workflows/release.yml) reads the commit messages
since the last tag, picks the next version, tags it and publishes a GitHub
release with binaries for Linux, macOS and Windows. So commit messages follow
[Conventional Commits](https://www.conventionalcommits.org/):

| Commit message starts with | Release |
|---|---|
| `fix:` | patch, 0.1.0 → 0.1.1 |
| `feat:` | minor, 0.1.0 → 0.2.0 |
| `feat!:` or a `BREAKING CHANGE:` footer | major once 1.0 is out; minor before that |
| `docs:`, `test:`, `ci:`, `chore:`, `refactor:` | no release |

Add a scope when it helps: `feat(readers): read Dapr components`.

## Pull requests

1. Fork the repo and branch from `main`.
2. Keep the change focused; one reader or one fix per pull request is easiest to review.
3. Run `make check`.
4. Open the pull request and fill in the template. Its title becomes the
   squashed commit message, so give it a Conventional Commit prefix.

All changes reach `main` through pull requests.

## Ground rules

- crossdep is read-only over the repos it scans. A reader may open files; it
  must never write, run or install anything in them.
- Secret files (`.env`, keys, certificates, Kubernetes Secrets) are never read,
  and secret-looking values are redacted before anything reaches the store or a model.
- Prefer a missed edge to a made-up one. Low-confidence guesses belong in the
  `inferred` or `mentioned` kinds, never `declared`.

## Code of conduct

This project follows the [Contributor Covenant](CODE_OF_CONDUCT.md). Report
problems privately as described there.

## License

By contributing, you agree that your contributions are licensed under the
[Apache License 2.0](LICENSE).

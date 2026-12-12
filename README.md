<div align="center">

# crossdep

**Find the dependencies between your services, with the evidence for every one.**

[![CI](https://github.com/vaibhav1805/crossdep/actions/workflows/test.yml/badge.svg)](https://github.com/vaibhav1805/crossdep/actions/workflows/test.yml)
[![Real data](https://github.com/vaibhav1805/crossdep/actions/workflows/real-data.yml/badge.svg?branch=main)](https://github.com/vaibhav1805/crossdep/actions/workflows/real-data.yml)
[![Release](https://img.shields.io/github/v/release/vaibhav1805/crossdep)](https://github.com/vaibhav1805/crossdep/releases)
[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26-00ADD8.svg)](go.mod)
[![Platforms](https://img.shields.io/badge/platforms-linux%20%7C%20macOS%20%7C%20windows-555.svg)](#quickstart-60-seconds)
[![MCP](https://img.shields.io/badge/MCP-8%20tools-7c3aed.svg)](docs/reference/mcp.md)
[![Accuracy](https://img.shields.io/badge/precision%20on%207%20real%20repos-1.00-2ea44f.svg)](docs/accuracy.md)

</div>

crossdep scans one or more repos and works out which services call which: over
HTTP, gRPC, topics, databases, caches and brokers. Every edge it stores carries
the file, line, reader and commit it came from, plus a confidence score, in a single
SQLite file that a CLI and an MCP server can query.

## Why

- **Know the blast radius before a change.** `crossdep dependents payments --depth 3`
  lists everything that breaks if `payments` does.
- **Onboard faster.** A new engineer gets a map of the system, and every arrow on it
  links back to the manifest or line of code that justifies it.
- **Give coding agents a map.** The MCP server lets an agent ask "who calls this
  service, and from which function?" instead of guessing from a single repo.

<p align="center">
  <img src="docs/images/architecture.svg" alt="crossdep pipeline: rule-based readers turn repos into evidence, an optional model pass writes claims that the readers verify, names are resolved, and everything lands in one SQLite store queried by the CLI and the MCP server" width="900">
</p>

crossdep does not parse source code. Code-level facts come from
[Graphify](https://github.com/safishamsi/graphify) or
[code-review-graph](https://github.com/tirth8205/code-review-graph) output when it is
present. crossdep adds what those tools don't: links *between* services, found in
contracts, deployment config, app config, source text, traces and tickets, and joined
on one set of names.

## Quickstart (60 seconds)

```sh
# install (Go 1.26+), or download a binary from GitHub Releases
go install github.com/vaibhav1805/crossdep/cmd/crossdep@latest

# scan one or more repos; they are only read, and the database lives elsewhere
crossdep scan ~/src/microservices-demo --db demo.db

crossdep deps checkoutservice --db demo.db     # what it calls
crossdep graph --db demo.db > graph.mmd        # Mermaid (or --format dot)
```

Real output on [GoogleCloudPlatform/microservices-demo](https://github.com/GoogleCloudPlatform/microservices-demo) (trimmed):

```
$ crossdep deps checkoutservice
checkoutservice depends on:
DEPTH  NODE                   KIND     VIA  LINK  EVIDENCE           CONF  FLAGS
1      cartservice            service       grpc  declared,inferred  0.94
1      currencyservice        service       grpc  declared,inferred  0.94
1      emailservice           service       grpc  declared,inferred  0.94
1      paymentservice         service       grpc  declared,inferred  0.94
1      productcatalogservice  service       grpc  declared,inferred  0.94
1      shippingservice        service       grpc  declared,inferred  0.94

$ crossdep edge checkoutservice paymentservice
checkoutservice -> paymentservice  [grpc]  confidence 0.94  evidence: declared,inferred
KIND      LINK  READER      SOURCE                                                           COMMIT/WINDOW  CONF  MATCH  DETAIL
declared  grpc  kubernetes  microservices-demo/kubernetes-manifests/checkoutservice.yaml:62  d2e4dbdd50de   0.80  exact  address in PAYMENT_SERVICE_ADDR
declared  grpc  kubernetes  microservices-demo/release/kubernetes-manifests.yaml:216         d2e4dbdd50de   0.80  exact  address in PAYMENT_SERVICE_ADDR
inferred  grpc  grpc-stubs  microservices-demo/src/checkoutservice/main.go:370               d2e4dbdd50de   0.70  exact  client stub for gRPC service PaymentService
```

Every query takes `--json`. The full walkthrough is in [docs/quickstart.md](docs/quickstart.md).

## Tested on real systems

CI scans seven public multi-service repos at pinned commits and compares the result
with a hand-written truth file for each ([testdata/real/](testdata/real/)).

| Repo | Edges found | Expected edges | Recall | Precision |
|---|---:|---:|---:|---:|
| [GoogleCloudPlatform/microservices-demo](https://github.com/GoogleCloudPlatform/microservices-demo) | 17 | 17 | 1.00 | 1.00 |
| [open-telemetry/opentelemetry-demo](https://github.com/open-telemetry/opentelemetry-demo) | 62 | 30 | 0.93 | 1.00 |
| [instana/robot-shop](https://github.com/instana/robot-shop) | 20 | 20 | 1.00 | 1.00 |
| [spring-petclinic/spring-petclinic-microservices](https://github.com/spring-petclinic/spring-petclinic-microservices) | 25 | 18 | 1.00 | 1.00 |
| [FudanSELab/train-ticket](https://github.com/FudanSELab/train-ticket) | 193 | 34 | 1.00 | 1.00 |
| [DescartesResearch/TeaStore](https://github.com/DescartesResearch/TeaStore) | 18 | 18 | 1.00 | 1.00 |
| [dotnet/eShop](https://github.com/dotnet/eShop) | 26 | 25 | 1.00 | 1.00 |

Expected edges were written from each project's README, compose files and code;
precision is measured over edges from the services each truth file lists as complete,
which is why "edges found" can exceed "expected". The two OpenTelemetry misses
are addresses set only in the demo's `.env` file, which crossdep never reads.
Compose `depends_on` on its own only orders startup, so it is not counted as a
call (see `--start-order`). Method and caveats:
[docs/accuracy.md](docs/accuracy.md).

Env files are never opened by default, because `.env`, `backend.env` and the
like usually hold secrets. Some projects commit them as plain configuration
and keep their service addresses nowhere else. `crossdep scan --committed-env`
reads an env file only when a compose `env_file` names it and git tracks it.
Lines under secret-looking keys (password, token, key, secret and similar)
are dropped whole and credentials in URLs are removed before anything is
analysed; an untracked env file is still refused.

This is `crossdep graph --format dot` on robot-shop, drawn with Graphviz
(also: [microservices-demo](docs/images/microservices-demo.svg),
[opentelemetry-demo](docs/images/opentelemetry-demo.svg)):

<p align="center">
  <img src="docs/images/robot-shop.svg" alt="robot-shop dependency graph: web calls cart, catalogue, payment, ratings, shipping and user; services use mongo, mysql, redis and rabbitmq" width="900">
</p>

## Features

**Evidence, graded and scored.** Each piece of evidence is one of four kinds,
strongest first: *observed* (traffic was seen), *declared* (config or a contract says
so), *inferred* (code suggests it) and *mentioned* (a person wrote it down). An edge's
confidence combines the best row of each kind (`1 − Π(1 − cᵢ)`, capped at 0.99), so
agreement between independent kinds raises confidence and ten copies of one config
file do not. Flags mark where sources disagree (`undeclared`, `possibly-dead`,
`retiring-mentioned`, `mentioned-only`, `unresolved-target`, `fuzzy-match`,
`ambiguous-alias`, `cross-repo`, `no-known-producer`, `no-known-consumer`); `crossdep conflicts`
lists them.

**Two tiers.** Tier 1 is service-to-service edges. Tier 2 is the code behind each
edge: the calling function in one service and the handler in the other.

<p align="center">
  <img src="docs/images/two-tier-checkout.svg" alt="microservices-demo checkoutservice with its service edges and the caller and handler functions behind them" width="760">
</p>

```
$ crossdep edge checkoutservice cartservice --code
checkoutservice -> cartservice: 4 code link(s)
ROLE     CALLER                                              CALLEE                                                                    READER
caller   .getUserCart() (src/checkoutservice/main.go:324)    -                                                                         grpc-stubs
caller   .emptyUserCart() (src/checkoutservice/main.go:332)  -                                                                         grpc-stubs
handler  -                                                   CartService.GetCart() (src/cartservice/src/services/CartService.cs:40)    grpc-stubs
handler  -                                                   CartService.EmptyCart() (src/cartservice/src/services/CartService.cs:45)  grpc-stubs
```

**Readers.** Each reader turns files into evidence rows. Adding one means
implementing the `Reader` interface in [`internal/readers`](internal/readers).

| Reader | Reads |
|---|---|
| `contracts` | OpenAPI 3 (provider and client copies), AsyncAPI 2 and 3, `.proto` services |
| `kubernetes` | workload env, ConfigMaps, Services (DNS aliases), ExternalName, `crossdep.io/depends-on` |
| `helm` | `values*.yaml` beside `Chart.yaml`, including umbrella charts |
| `compose` | `docker-compose*.yml`: depends_on, links, environment, build context |
| `config` | `.env.example`-style templates, `application*.yml/properties`, `appsettings.json` |
| `code-literals` | addresses of known services written as string literals in source |
| `grpc-stubs` | protoc-generated client and server names, paired rpc by rpc |
| `graphify`, `code-review-graph` | cross-service links from their output, opened read-only |
| `observed` | `--observed`: JSONL edges or a `traces_service_graph_request_total` dump |
| `mentions` | `--mentions`: JSONL exported from Jira or Confluence |
| `crossdeps` | `crossdeps.yaml` claims from the model pass (`--docs`) |

Live Prometheus/Tempo and Jira/Confluence sources exist as interfaces with stub
implementations; use exported files for now.

**Optional model pass, verified.** `crossdep docs ROOT --out DIR` has a model write
one structure doc per service, with file-and-line evidence. `crossdep yaml DIR --check ROOT`
turns the docs into `crossdeps.yaml` claims and records which rule-based readers back
each one, so the model never checks itself. Model claims score as *inferred* and never
outrank config or traffic. Set `CROSSDEP_LLM` (`anthropic`, `bedrock` or `command`)
and `CROSSDEP_MODEL=<model id>`; there is no default model.

**Semantic search.** `crossdep scan --docs DIR` (or `crossdep ingest --docs DIR`) loads
the docs into SQLite full-text search plus optional embeddings, and
`crossdep find "who stores shopping carts"` returns services ranked by keyword,
semantic or hybrid match. `crossdep owner FILE` says which service owns a file.

**MCP server.** `crossdep mcp --db crossdep.db` serves eight read-only tools over stdio:
`list_services`, `get_dependencies`, `get_dependents`, `get_edge_evidence`,
`list_conflicts`, `find_services`, `get_edge_code`, `get_owner`. Register it with any
MCP client:

```json
{ "mcpServers": { "crossdep": { "command": "/path/to/crossdep", "args": ["mcp", "--db", "/path/to/crossdep.db"] } } }
```

## Safety

- **Read-only over scanned repos.** Nothing is written inside a scan root; `scan` and
  `docs` refuse an output path inside one. git is only asked for `rev-parse HEAD` and
  `status`.
- **Secrets are never read.** `.env`, `*.env`, key and certificate files, `.npmrc`,
  `.netrc`, credentials files, Terraform state and anything named `secret` are skipped
  unopened (`.env.example`/`.sample`/`.template` are read). Kubernetes `Secret`,
  `SealedSecret` and `ExternalSecret` objects and `secretKeyRef` values are skipped,
  config keys that look like passwords, tokens or keys are ignored, and credentials in
  URLs are stripped before anything is stored. The scan reports how many
  secret-looking files it skipped.
- **Known limit:** some projects keep plain service addresses in a committed `.env`
  (the OpenTelemetry demo does). crossdep still skips it, so those links must come
  from compose, manifests or code.

## Documentation

| Page | Covers |
|---|---|
| [Quickstart](docs/quickstart.md) | install, first scan, first queries |
| [Concepts](docs/concepts.md) | services and aliases, evidence kinds, scoring, flags, tiers |
| [CLI reference](docs/reference/cli.md) | every command and flag |
| [MCP reference](docs/reference/mcp.md) | the eight tools and their inputs |
| [Accuracy](docs/accuracy.md) | how the real-data numbers are measured |
| [FAQ](docs/faq.md) | common questions |

For repos with an unusual layout, `crossdep.yaml` can declare services, aliases and
ignore globs; see [crossdep.example.yaml](crossdep.example.yaml).

## Development

```sh
make check      # go test, go vet, gofmt and the docs check
make diagrams   # redraw docs/images (needs Graphviz)
```

- **Mock data** ([test.yml](.github/workflows/test.yml), every push and pull request,
  no network): every reader on small generated repos, including malformed input,
  symlinks and cancelled scans; the store's scoring, flags and alias joins; the CLI
  and every MCP tool end to end on `testdata/shop`, a five-service fixture with a
  planted `.env` and a k8s Secret that the tests check never reach the database.
- **Real data** ([real-data.yml](.github/workflows/real-data.yml), pull requests,
  pushes to main, weekly and on demand): clones the seven repos above at pinned commits, builds
  Graphify and code-review-graph output, and checks each truth file. To run it
  locally, point `CROSSDEP_REAL_MICROSERVICES_DEMO`, `CROSSDEP_REAL_OTEL_DEMO`,
  `CROSSDEP_REAL_ROBOT_SHOP`, `CROSSDEP_REAL_PETCLINIC`, `CROSSDEP_REAL_TRAIN_TICKET`,
  `CROSSDEP_REAL_TEASTORE` and `CROSSDEP_REAL_ESHOP`
  at clones and run `go test -run Real ./cmd/crossdep/`; tests without a clone skip.

## Contributing

Issues and pull requests are welcome; see [CONTRIBUTING.md](CONTRIBUTING.md). Commit
messages follow [Conventional Commits](https://www.conventionalcommits.org/).

## License

Apache 2.0. See [LICENSE](LICENSE).

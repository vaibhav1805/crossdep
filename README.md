# crossdep

Cross-service dependency discovery. crossdep answers "which services depend on
which, and how sure are we?" across many repos, and keeps the evidence for every
answer so a person or an agent can check it.

It does **not** parse source code. Code graphs already exist
([Graphify](https://github.com/safishamsi/graphify),
[code-review-graph](https://github.com/tirth8205/code-review-graph)); crossdep reads
their output and adds what they don't do: links *between* services, found in
contracts, deployment config, runtime traces and docs, joined on one set of names.

```
$ crossdep dependents payments --depth 2
DEPTH  NODE           KIND     VIA                    LINK     EVIDENCE                     CONF  FLAGS
1      orders         service                         grpc     observed,declared,mentioned  0.99  retiring-mentioned
1      notifications  service  topic:payment.settled  async    declared                     0.75
1      notifications  service                         code     inferred                     0.60
2      web            service  orders                 http     observed,declared,mentioned  0.99
2      inventory      service  orders                 network  observed                     0.90  undeclared
```

## How it works

1. **Scope.** Each scan root is walked read-only. A directory with a `go.mod`,
   `package.json`, `pyproject.toml`, `pom.xml`, `Dockerfile` and the like is a
   service, named from its manifest. `crossdep.yaml` can declare services, aliases
   and ignore globs when the layout isn't obvious (see `crossdep.example.yaml`).
2. **Readers** turn files into *evidence rows*: `from → to`, a link kind (http,
   grpc, publish/consume, database, cache, broker, code, mention) and where it came
   from (file and line, commit, or time window).
3. **Aliases.** Every name a service is known by (`payments-svc`,
   `payments-svc.shop.svc.cluster.local`, `payments.v1.PaymentService`, `app: payments`)
   resolves to one node. Exact and strong matches first; fuzzy matches
   (`payments-api` → `payments`) are allowed but flagged and lower the confidence.
4. **Scoring.** Evidence is one of four kinds, strongest first:

   | kind       | meaning                                   | from                                  |
   |------------|-------------------------------------------|---------------------------------------|
   | observed   | traffic was seen                          | trace service graphs, exported edges  |
   | declared   | config or a contract says so              | OpenAPI/AsyncAPI/proto, k8s, Helm, compose, env/config |
   | inferred   | code suggests it                          | Graphify, code-review-graph           |
   | mentioned  | a person wrote it down                    | Jira, Confluence, ADRs (exported)     |

   An edge's confidence combines the best row of each kind
   (`1 − Π(1 − cᵢ)`, capped at 0.99). Ten config files saying the same thing do
   not beat one config file plus one trace: agreement between *independent* kinds
   is what raises confidence.
5. **Flags** mark where the sources disagree. These are the interesting edges:

   | flag                   | meaning |
   |------------------------|---------|
   | `undeclared`           | seen in traffic, but no config, contract or code mentions it |
   | `possibly-dead`        | declared, the caller is traced, yet no traffic was seen |
   | `retiring-mentioned`   | a ticket or doc talks about retiring/decommissioning it |
   | `mentioned-only`       | only a person's note says it exists |
   | `unresolved-target`    | points at a name that matches no known service |
   | `fuzzy-match`, `ambiguous-alias` | the name join was a guess |
   | `no-known-producer`, `no-known-consumer` | a topic with only one side |

Async links are modelled through topic nodes (`topic:order.created`); queries
derive the service-to-service link and show the topic in the `VIA` column.

## Readers

| reader            | reads                                                     | status |
|-------------------|-----------------------------------------------------------|--------|
| contracts         | OpenAPI 3 (provider + client copies), AsyncAPI 2 and 3, `.proto` services | done |
| kubernetes        | Deployments/StatefulSets/Jobs/Rollouts env, ConfigMaps, Services (DNS aliases), ExternalName, `crossdep.io/depends-on` annotation | done |
| helm              | `values*.yaml` next to `Chart.yaml`                        | done |
| compose           | `docker-compose*.yml`: depends_on, links, environment, build context | done |
| config            | `.env.example`-style templates, `application*.yml/properties`, `appsettings.json`, `config/settings.yaml` | done |
| graphify          | `graphify-out/graph.json` (or `--graphify FILE`), cross-service relations only | done |
| code-review-graph | `.code-review-graph/graph.db` (or `--crg FILE`), opened read-only | done |
| observed          | `--observed`: JSONL edges or a Prometheus/Tempo `traces_service_graph_request_total` dump | done |
| mentions          | `--mentions`: JSONL `{from,to,source,text}` exported from Jira/Confluence | done |
| live traces       | query Prometheus/Tempo directly (`TraceSource` interface) | stub |
| live Jira/Confluence | query the APIs directly (`TicketSource` interface)     | stub |

Adding a reader means implementing one interface in `internal/readers`:
`Name() string` and `Read(*scope.Scope) (*model.Batch, error)`.

## Run it

Needs Go 1.26 or newer.

```sh
go build -o crossdep ./cmd/crossdep

# scan one or more repos (paths are only read)
./crossdep scan ~/src/shop ~/src/platform \
    --observed service-graph.prom --mentions jira-export.jsonl

./crossdep services
./crossdep deps orders
./crossdep dependents payments --depth 3 --min-confidence 0.6
./crossdep edge web orders          # every piece of evidence for one edge
./crossdep conflicts --flag possibly-dead
```

Every query takes `--json`. Try it on the bundled fixture:

```sh
./crossdep scan testdata/shop --db /tmp/shop.db \
    --graphify testdata/inputs/graphify-graph.json \
    --observed testdata/inputs/observed.prom \
    --mentions testdata/inputs/mentions.jsonl
./crossdep conflicts --db /tmp/shop.db
```

### MCP

`crossdep mcp --db crossdep.db` serves five read-only tools over stdio:
`list_services`, `get_dependencies`, `get_dependents`, `get_edge_evidence`,
`list_conflicts`. For Claude Code:

```sh
claude mcp add crossdep -- /path/to/crossdep mcp --db /path/to/crossdep.db
```

## Safety

- **Read-only over scanned repos.** Nothing is written inside a scan root; the
  scan refuses a `--db` path inside one. git is only asked for `rev-parse HEAD`
  and `status`.
- **Secrets are never read.** `.env`, `*.env`, key and certificate files,
  `.npmrc`, `.netrc`, credentials files, Terraform state and anything named
  `secret` are skipped unopened (`.env.example`/`.sample`/`.template` are read).
  Kubernetes `Secret`, `SealedSecret` and `ExternalSecret` objects and
  `secretKeyRef` values are skipped. Config keys that look like passwords, tokens
  or keys are ignored, and credentials in URLs are stripped before anything is
  stored. The scan prints how many secret-looking files it skipped.

## Relation to semanticmesh

crossdep keeps semanticmesh's good ideas (evidence with confidence and
provenance, service aliases, SQLite, MCP) and drops its source parsers in favour
of existing code graphs. It shares no code with it.

## Development

```sh
go vet ./... && go test ./...
```

`testdata/shop` is a five-service fixture (Node, Go, Python, Java, plus a worker)
with k8s, Helm and compose files, a planted `.env` and a k8s Secret that the
tests check never reach the database.

## Licence

Apache 2.0. See `LICENSE`.

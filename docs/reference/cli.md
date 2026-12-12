# CLI reference

This page lists every `crossdep` command, every flag and every environment
variable the code reads. It is written from `cmd/crossdep/main.go`,
`cmd/crossdep/stages.go` and `cmd/crossdep/graph.go`. Examples were run
against databases built from the pinned demo repos used in
[accuracy testing](../accuracy.md) and from the bundled fixture in
`testdata/shop`; output is trimmed where marked.

For a first run, see the [quickstart](../quickstart.md). For what evidence
kinds, confidence and flags mean, see [concepts](../concepts.md).

- [Conventions](#conventions)
- [Flags](#flags)
- Build and load: [scan](#scan), [docs](#docs), [yaml](#yaml), [ingest](#ingest)
- Query: [services](#services), [deps](#deps), [dependents](#dependents),
  [edge](#edge), [conflicts](#conflicts), [graph](#graph), [find](#find),
  [owner](#owner)
- Serve and misc: [mcp](#mcp), [version](#version), [help](#help)
- [Input files](#input-files)
- [Environment variables](#environment-variables)

## Conventions

```
crossdep COMMAND [flags] [ARGS...]
```

- **One flag set for all commands.** Every command parses the same set of
  flags. A flag that a command does not use is accepted and ignored.
- **Flags can go anywhere.** `crossdep deps orders --depth 2` and
  `crossdep deps --depth 2 orders` are the same. Use `--` to stop flag
  parsing.
- **Repeatable flags.** `--service`, `--check`, `--graphify`, `--crg`,
  `--observed` and `--mentions` can be given more than once.
- **Names.** Any command that takes a SERVICE (or FROM/TO) accepts any name
  the node is known by: its id, a repo-qualified name (`repo/service`), a
  Kubernetes Service DNS name, a host, a gRPC service name, a manifest
  name, or a topic name. A node id wins, then exact aliases, then a fuzzy match. A
  name that equally fits more than one node (`user` when two repos have
  one) is an error that lists them.
- **Exit status.** `0` on success, including queries that find nothing
  (`deps x` prints `x: none found`, `conflicts` prints `no conflicts`).
  `1` on any error; the message goes to standard error prefixed with
  `crossdep:`. There is no exit code that signals "conflicts found"; use
  `--json` and a filter if you need that (see the [FAQ](../faq.md#can-i-run-it-in-ci)).
- **Read-only queries.** Every query command opens the database read-only.
  Only `scan` (replaces the file) and `ingest` (updates the docs tables)
  write to it.
- **JSON.** `--json` prints indented JSON on standard output for every
  command except `graph`, `mcp`, `version` and `help`.

## Flags

| Flag | Type | Default | Used by |
|---|---|---|---|
| `--db PATH` | string | `$CROSSDEP_DB`, else `crossdep.db` in the current directory | every command except `docs`, `yaml`, `version`, `help` |
| `--json` | bool | false | all commands except `graph`, `mcp`, `version`, `help` |
| `--min-confidence C` | float | 0 | `deps`, `dependents`, `graph` |
| `--depth N` | int | 1 | `deps`, `dependents` |
| `--kind K` | string | all | `services` |
| `--flag F` | string | all | `conflicts` |
| `--start-order` | bool | false | `deps`, `dependents`, `graph`, `services`, `conflicts`: also show compose `depends_on` links that only order startup |
| `--code` | bool | false | `edge`, `graph` |
| `--format F` | `mermaid` or `dot` | `mermaid` | `graph` |
| `--service NAME` | string, repeatable | all | `graph` (keep edges touching NAME), `docs` (describe only NAME) |
| `--mode M` | `keyword`, `semantic`, `hybrid` | `hybrid` | `find` |
| `--limit N` | int | 5 | `find` |
| `--config FILE` | string | `crossdep.yaml` at the top of the first root, if present | `scan`, `docs`, `yaml --check` |
| `--graphify FILE` | string, repeatable | none | `scan`, `yaml --check`; `docs` uses it to rank code files |
| `--crg FILE` | string, repeatable | none | `scan`, `yaml --check` |
| `--observed FILE` | string, repeatable | none | `scan`, `yaml --check` |
| `--mentions FILE` | string, repeatable | none | `scan`, `yaml --check` |
| `--docs DIR` | string | none | `scan` (add claims and ingest docs), `ingest` (required) |
| `--out DIR` | string | none | `docs` (required) |
| `--budget BYTES` | int | 150000 | `docs` |
| `--force` | bool | false | `docs` |
| `--parallel N` | int | 2 | `docs` |
| `--check ROOT` | string, repeatable | none | `yaml` |

`crossdep COMMAND -h` prints the same usage as `crossdep help`. An unknown
command fails at once with `unknown command "NAME"; run crossdep help`.

---

## scan

```
crossdep scan [--db PATH] [--config FILE] [--graphify FILE]... [--crg FILE]...
              [--observed FILE]... [--mentions FILE]... [--docs DIR] [--json] ROOT...
```

Walks each ROOT read-only, runs every reader, resolves names to nodes, scores
edges and writes a **new** database.

- Needs at least one ROOT. Several roots are scanned into one graph.
- Refuses a `--db` path inside any ROOT: crossdep never writes into scanned
  repos.
- If the database file exists and is a crossdep database, it is replaced.
  If it exists and is anything else, the scan stops with
  `exists and is not a crossdep database; choose another --db`.
- Readers that always run: `contracts`, `kubernetes`, `helm`, `compose`,
  `aspire`, `config`, `spring-cloud`, `monitoring`, `code-literals`,
  `registry-enums`, `grpc-stubs`, plus `graphify` and
  `code-review-graph`, which pick up `graphify-out/graph.json` and
  `.code-review-graph/graph.db` inside a root on their own and any file
  passed with `--graphify` / `--crg`.
- `--observed` adds the `observed` reader, `--mentions` the `mentions` reader.
- `--docs DIR` adds the `crossdeps` reader (the `crossdeps.yaml` files that
  [`yaml`](#yaml) wrote under DIR) and then ingests the structure docs under
  DIR for [`find`](#find), as [`ingest`](#ingest) does. Vectors from the old
  database are reused for passages that did not change. If an embedder is
  configured (see [environment variables](#environment-variables)), new
  passages are sent to it.
- Secret-looking files are skipped unopened and counted.

Output: one summary line, optional code-graph and docs lines, the number of
skipped secret files, the folders with build files that are not services
(libraries, test projects, tool modules, base images, an Aspire AppHost; see
[concepts](../concepts.md#services-and-nodes)), `note:` lines (what each code
graph held) and `warning:` lines, then the database path.

Example, on the bundled fixture:

```
$ crossdep scan testdata/shop --db /tmp/docrun/shop.db \
    --graphify testdata/inputs/graphify-graph.json \
    --observed testdata/inputs/observed.prom \
    --mentions testdata/inputs/mentions.jsonl
scanned 1 root(s): 6 services, 13 nodes, 29 evidence rows, 17 edges (3 flagged)
code graph: 4 code nodes, 2 links from service edges to code
skipped 1 secret-looking file(s) unread
note: code-literals: 2 source files, 0 service addresses found in string literals
note: graphify inputs/graphify-graph.json: 3 code links, 2 inside known services, 2 across services (1 service pairs)
database: /tmp/docrun/shop.db
```

JSON shape (`--json`, same fixture without the extra inputs):

```json
{
  "db": "/tmp/docrun/shop.db",
  "docs": null,
  "not_services": null,
  "secret_files_skipped": 1,
  "summary": {
    "services": 6,
    "nodes": 13,
    "evidence": 22,
    "edges": 15,
    "flagged_edges": 1,
    "code_nodes": 0,
    "code_links": 0,
    "notes": [
      "code-literals: 2 source files, 0 service addresses found in string literals"
    ]
  }
}
```

`not_services` lists the folders that were left out, each as
`"path: reason"` (`null` when there are none). `summary` may also carry `warnings`. `docs` is `null` without `--docs`;
with it, it has the shape shown under [ingest](#ingest).

## docs

```
crossdep docs ROOT... --out DIR [--budget BYTES] [--service NAME]... [--force]
              [--parallel N] [--graphify FILE]... [--config FILE] [--json]
```

Stage 1 of the optional model pass. For each service found in the ROOTs, a
model reads a selection of the service's files and writes one **structure
doc**: `DIR/<repo>/services/<service>.md`, Markdown with YAML front matter.
It also writes `DIR/<repo>/index.md`, a table of the docs.

This command needs model credentials (see [model provider](#model-provider)).
It does not touch the database.

What it does, from `internal/describe`:

- Refuses an `--out` folder inside any ROOT.
- Per service, sends: the service and repo name, the list of the service's
  files, the names of the other services in the scan, and the text of files
  up to `--budget` bytes. Files are picked in this order: READMEs, other
  docs, contracts (`.proto`, OpenAPI, AsyncAPI), manifests, config, code
  (ranked by Graphify node count when `--graphify` is given), tests. Lock
  files, binaries, images and generated stubs are not sent.
- Secret files are never read. In the files that are sent, values of
  secret-looking keys and common token shapes are replaced with
  `<redacted>` before sending.
- Every claim in the answer must quote a file and line. Quotes are checked
  against the text that was sent: claims whose quote cannot be found are
  dropped (counted as "dropped by the quote check"), and quotes found on
  other lines are moved to the right lines.
- An answer that is not the expected JSON is retried once.
- A doc is skipped as **unchanged** when its inputs, the prompt version and
  the provider and model name are the same as last time, and **kept** when
  a person set `generated.edited: true` in its front matter. `--force`
  rewrites both.
- `--service NAME` describes only the named services. `--parallel N`
  describes N services at once (default 2).
- Progress lines go to standard error.

Output (format from the code):

```
wrote N doc(s), N unchanged, N kept (edited by a person), N failed
claims kept: N; dropped by the quote check: N; quotes moved to the right lines: N
failed: <service>: <error>
docs: /abs/path/to/DIR
```

Example:

```
$ CROSSDEP_MODEL='<model id>' ANTHROPIC_API_KEY=... \
    crossdep docs ~/src/shop --out ~/crossdep-docs
```

`--json` prints the run result with Go field names: `Written` (doc paths),
`Unchanged`, `Kept` (service names), `Failed` (service to error),
`Claims`, `Rejected`, `Relocated` (counts).

## yaml

```
crossdep yaml DIR [--check ROOT]... [--config FILE] [--graphify FILE]...
                  [--crg FILE]... [--observed FILE]... [--mentions FILE]... [--json]
```

Stage 2. Reads the structure docs under DIR (either `DIR/services/` or
`DIR/<repo>/services/`) and writes one `DIR/<repo>/crossdeps.yaml` per repo:
the services, what they provide and what they depend on, with the quoted
evidence. It is built from the docs only, never from code, and it calls no
model. Entries a person added by hand are kept.

With `--check ROOT`, crossdep first scans the ROOTs into a temporary database
using only the rule-based readers (not the `crossdeps.yaml` claims, so a
model claim never backs itself) and records, for each dependency, which
readers back it (`check.backed_by`), its confidence, flags and the node it
resolved to. The other input flags apply to that check scan.

Output:

```
REPO  SERVICES  DEPENDENCIES  BACKED BY READERS  MODEL ONLY  REJECTED CLAIMS  FILE
```

`BACKED BY READERS` and `MODEL ONLY` show `-` without `--check`. `--json`
prints a list of rows with Go field names: `Repo`, `File`, `Services`,
`Deps`, `Backed`, `Unbacked`, `Rejected`.

Example:

```
$ crossdep yaml ~/crossdep-docs --check ~/src/shop
```

Then load the claims with `crossdep scan ~/src/shop --docs ~/crossdep-docs`.
Claims made only by the model score as `inferred` and, when no other reader
backs the edge, carry the `model-only` flag. Entries written by a person
score as `declared`.

## ingest

```
crossdep ingest --docs DIR [--db PATH] [--json]
```

Loads the structure docs under DIR into an existing database for
[`find`](#find) and [`owner`](#owner), without rescanning. Unchanged docs are
left alone, changed docs are replaced, docs whose file is gone are removed.
With an embedder configured, passages without a vector are embedded; without
one, only keyword search is available.

Output (format from the code):

```
docs: N (N added, N updated, N unchanged, N removed), N passages, N embedded and N reused with <embedder>
docs for services not in the graph: a, b
```

Without an embedder the first line ends in
`, keyword search only (no embedder configured)`.

JSON shape:

```json
{
  "docs": 0, "added": 0, "updated": 0, "unchanged": 0, "removed": 0,
  "unmatched_services": ["..."],
  "chunks": 0, "embedded": 0, "vectors_reused": 0, "embedder": "hash-512"
}
```

Example:

```
$ CROSSDEP_EMBED=hash crossdep ingest --docs ~/crossdep-docs --db shop.db
```

## services

```
crossdep services [--kind K] [--db PATH] [--json]
```

Lists nodes: services, databases, caches, brokers, topics and external
hosts, with how many edges leave and enter each, the source path and the
aliases. `--kind` is one of `service`, `database`, `cache`, `broker`,
`topic`, `external`.

```
$ crossdep services --db microservices-demo.db --kind service
NODE                      KIND     DEPENDS ON  DEPENDENTS  PATH                                             ALIASES
adservice                 service  0           1           microservices-demo/src/adservice                 grpc:hipstershop.adservice, hipstershop.adservice, microservices-demo…
cartservice               service  1           2           microservices-demo/src/cartservice/src           grpc:hipstershop.cartservice, hipstershop.cartservice, microservices-…
checkoutservice           service  6           1           microservices-demo/src/checkoutservice           github.com/googlecloudplatform/microservices-demo/src/checkoutservice…
(trimmed)
```

JSON is a list of nodes:

```json
[
  {
    "id": "redis-cart",
    "kind": "cache",
    "origin": "kubernetes:microservices-demo/kubernetes-manifests/cartservice.yaml",
    "dependents": 1,
    "dependencies": 0
  }
]
```

Other fields, when known: `path`, `repo`, `commit`, `aliases`.

## deps

```
crossdep deps SERVICE [--depth N] [--min-confidence C] [--db PATH] [--json]
```

What SERVICE depends on. Follows outgoing edges, and through topics that
SERVICE consumes, the services that publish to them (shown with link `async`
and the topic in `VIA`). `--depth N` follows N hops; at depth 2 and more,
`VIA` names the hop it came through. Edges below `--min-confidence` are
dropped. Rows are sorted by depth, then confidence.

```
$ crossdep deps checkoutservice --db microservices-demo.db
checkoutservice depends on:
DEPTH  NODE                   KIND     VIA  LINK  EVIDENCE           CONF  FLAGS
1      cartservice            service       grpc  declared,inferred  0.94
1      currencyservice        service       grpc  declared,inferred  0.94
1      emailservice           service       grpc  declared,inferred  0.94
1      paymentservice         service       grpc  declared,inferred  0.94
1      productcatalogservice  service       grpc  declared,inferred  0.94
1      shippingservice        service       grpc  declared,inferred  0.94
```

JSON: `{"service": <resolved id>, "deps": [Hop...]}`. A Hop is:

```json
{
  "node": "redis-cart",
  "kind": "cache",
  "depth": 1,
  "edge_kinds": ["cache"],
  "evidence_kinds": ["declared"],
  "confidence": 0.8
}
```

plus `via` and `flags` when set. Note the key is `deps` here; the MCP tool
`get_dependencies` uses `dependencies`.

## dependents

```
crossdep dependents SERVICE [--depth N] [--min-confidence C] [--db PATH] [--json]
```

Who depends on SERVICE: its blast radius. The mirror of [`deps`](#deps):
incoming edges, plus consumers of topics SERVICE publishes to.

```
$ crossdep dependents payments --depth 2 --db /tmp/docrun/shop.db
payments is depended on by:
DEPTH  NODE           KIND     VIA                    LINK     EVIDENCE                     CONF  FLAGS
1      orders         service                         grpc     observed,declared,mentioned  0.99  retiring-mentioned
1      notifications  service  topic:payment.settled  async    declared                     0.75
1      notifications  service                         code     inferred                     0.60
2      web            service  orders                 http     observed,declared,mentioned  0.99
2      inventory      service  orders                 network  observed                     0.90  undeclared
2      inventory      service  topic:order.created    async    declared                     0.80
```

JSON: `{"service": <resolved id>, "dependents": [Hop...]}`.

## edge

```
crossdep edge FROM TO [--code] [--db PATH] [--json]
```

One edge and every piece of evidence behind it: evidence kind, link kind,
reader, file and line (or ticket or telemetry source), commit or time
window, the row's confidence, and how the two names were matched (`MATCH`:
`exact`, `created` for a target that matched no known node, `fuzzy`,
`ambiguous`). Fails with `no edge from X to Y` if there is none.

```
$ crossdep edge checkoutservice paymentservice --db microservices-demo.db
checkoutservice -> paymentservice  [grpc]  confidence 0.94  evidence: declared,inferred
KIND      LINK  READER      SOURCE                                                           COMMIT/WINDOW  CONF  MATCH  DETAIL
declared  grpc  kubernetes  microservices-demo/kubernetes-manifests/checkoutservice.yaml:62  d2e4dbdd50de   0.80  exact  address in PAYMENT_SERVICE_ADDR
declared  grpc  kubernetes  microservices-demo/kustomize/base/checkoutservice.yaml:62        d2e4dbdd50de   0.80  exact  address in PAYMENT_SERVICE_ADDR
declared  grpc  kubernetes  microservices-demo/release/kubernetes-manifests.yaml:216         d2e4dbdd50de   0.80  exact  address in PAYMENT_SERVICE_ADDR
inferred  grpc  grpc-stubs  microservices-demo/src/checkoutservice/main.go:370               d2e4dbdd50de   0.70  exact  client stub for gRPC service PaymentService
```

JSON: `{"edge": Edge, "evidence": [EvidenceRow...]}`.

```json
{
  "edge": {
    "from": "cartservice",
    "to": "redis-cart",
    "to_kind": "cache",
    "edge_kinds": ["cache"],
    "evidence_kinds": ["declared"],
    "confidence": 0.8,
    "evidence_count": 4
  },
  "evidence": [
    {
      "kind": "declared",
      "edge_kind": "cache",
      "reader": "kubernetes",
      "source": "microservices-demo/kubernetes-manifests/cartservice.yaml",
      "line": 51,
      "commit": "d2e4dbdd50def1eb3afd8a73e0900628fd95fa53",
      "confidence": 0.8,
      "resolution": "exact",
      "from_raw": "cartservice",
      "to_raw": "redis-cart",
      "detail": "address in REDIS_ADDR"
    }
  ]
}
```

Edge also has `flags`; evidence rows also have `window_from` and
`window_to` for observed rows.

### edge --code

With `--code`, `edge` prints the tier 2 view instead: the code behind the
edge. Rows have a role: `caller` (the code in FROM that makes the call),
`handler` (the code in TO that serves it) or `code-link` (a code-graph link
that crosses the two services).

```
$ crossdep edge checkoutservice paymentservice --code --db microservices-demo.db
checkoutservice -> paymentservice: 2 code link(s)
ROLE     CALLER                                           CALLEE                 SEEN AT                          READER
caller   .chargeCard() (src/checkoutservice/main.go:369)  -                                                   src/checkoutservice/main.go:370  grpc-stubs
handler  -                                                PaymentService.Charge  src/paymentservice/server.js:91  grpc-stubs
```

The caller and callee columns name the nearest code-graph node at or above
the line. A handler maps to a node only when the node's label names the RPC;
otherwise, as here, the column shows the symbol the reader cited
(`PaymentService.Charge`). `SEEN AT` is the line where the call or handler
was found.

JSON: `{"from": id, "to": id, "code": [CodeLink...]}`, where a CodeLink has
`role`, `caller` and/or `callee` (each `{id, service, repo, label, file,
line}`), `file`, `line`, `symbol` (for example `PaymentService.Charge`),
`reader` and optional `detail`. With no code linked the text output is
`FROM -> TO: no code linked to this edge`.

## conflicts

```
crossdep conflicts [--flag F] [--db PATH] [--json]
```

Edges that carry at least one flag, most important first: `undeclared`,
`possibly-dead`, `retiring-mentioned`, `no-known-producer`,
`no-known-consumer`, `ambiguous-alias`, `unresolved-target`, `model-only`,
`mentioned-only`, `fuzzy-match`. Edges whose only flag is `start-order` are
left out unless you pass `--start-order` or `--flag start-order`. `--flag`
keeps edges with that flag. See
[concepts](../concepts.md) for what each flag means.

```
$ crossdep conflicts --db /tmp/docrun/shop.db
FLAGS                            FROM       TO              LINK     EVIDENCE                     CONF
undeclared                       inventory  orders          network  observed                     0.90
possibly-dead,unresolved-target  inventory  legacy-catalog  http     declared                     0.65
retiring-mentioned               orders     payments        grpc     observed,declared,mentioned  0.99
```

With nothing flagged it prints `no conflicts` and exits 0. JSON is a list
of Edge objects (as under [edge](#edge)) with `flags` set.

## graph

```
crossdep graph [--format mermaid|dot] [--service NAME]... [--min-confidence C]
               [--code] [--db PATH]
```

Draws the tier 1 graph. Mermaid renders on GitHub; DOT is for Graphviz.

- `--service NAME` keeps only edges with NAME at either end (repeatable).
- `--min-confidence C` drops weaker edges.
- `--code` adds, for each drawn edge, the caller and handler code in a box
  per service and a dashed `calls` arrow between them.
- Line style follows the strongest evidence kind: in Mermaid `==>` for
  observed, `-->` for declared, `-.->` for inferred or mentioned; in DOT a
  thick line for observed, dashed for inferred, dotted for mentioned.
- Node shape follows kind: databases and caches are cylinders, brokers
  hexagons, topics flags, external hosts ovals.
- No `--json`. An unknown format fails with
  `unknown --format "svg": use mermaid or dot`.

```
$ crossdep graph --db microservices-demo.db --service paymentservice --code
flowchart LR
  n_checkoutservice["checkoutservice"]:::service
  n_paymentservice["paymentservice"]:::service
  n_checkoutservice -->|grpc| n_paymentservice
  subgraph c_checkoutservice["checkoutservice code"]
    k_microservices_demo_checkoutservice_checkoutservice_chargecard[".chargeCard()"]:::code
  end
  n_checkoutservice --- c_checkoutservice
  subgraph c_paymentservice["paymentservice code"]
    k_ref_src_paymentservice_server_js_91["PaymentService.Charge"]:::code
  end
  n_paymentservice --- c_paymentservice
  k_microservices_demo_checkoutservice_checkoutservice_chargecard -. calls .-> k_ref_src_paymentservice_server_js_91
  classDef service fill:#e8f0fe,stroke:#3367d6,color:#1a1a1a
  (classDef lines trimmed)
```

To render an SVG: `crossdep graph --format dot --db robot-shop.db | dot -Tsvg -o robot-shop.svg`.

## find

```
crossdep find QUERY... [--mode keyword|semantic|hybrid] [--limit N] [--db PATH] [--json]
```

Finds services by what they do, searching the structure docs loaded by
[`ingest`](#ingest) or `scan --docs`. Words after `find` are joined into one
query. Passages are ranked and grouped by service; each hit shows the
matching passages and the `file:line` evidence they cite.

- `keyword` uses SQLite full-text search (BM25).
- `semantic` compares embeddings. It needs an embedder and passages
  embedded with that same embedder; otherwise it fails and says what is
  missing.
- `hybrid` (the default) fuses both. Without an embedder, or without
  vectors for it, it falls back to keyword search and prints
  `note: keyword search only: no embedder configured or no vectors for it`.
- `--limit N` caps the number of services (default 5).

The databases built for the examples on this page hold no structure docs
(they were scanned without the model pass), so `find` fails on them:

```
$ crossdep find "charges credit cards" --db microservices-demo.db
crossdep: no structure docs in this database; run `crossdep ingest --docs DIR` or scan with --docs
```

With docs loaded, output has this form (from the code):

```
1. <service>  (score 0.0123, hybrid)
   <heading>: <passage text, up to 160 characters>
     evidence: <file>:<lines>, ...
```

JSON:

```json
{
  "query": "charges credit cards",
  "mode": "hybrid",
  "note": "...",
  "services": [
    {
      "service": "...",
      "in_graph": true,
      "score": 0.0,
      "passages": [
        {"service": "...", "repo": "...", "doc": "...", "heading": "...", "text": "...",
         "evidence": ["file:line"], "code_nodes": ["..."], "score": 0.0}
      ]
    }
  ]
}
```

## owner

```
crossdep owner FILE|CODE_NODE [--db PATH] [--json]
```

Which service owns a file or a code-graph node. A FILE can be repo-relative,
`repo/path` or absolute. crossdep tries, in order: an exact code node id, a
file known to the code graph, then the longest service path that contains
the file. It also lists the code nodes in that file (up to 50) and up to 5
doc passages that cite it, when docs are loaded.

```
$ crossdep owner src/checkoutservice/main.go --db microservices-demo.db
src/checkoutservice/main.go is owned by checkoutservice (code graph)

$ crossdep owner microservices-demo:src_checkoutservice_main_main --db microservices-demo.db
microservices-demo:src_checkoutservice_main_main is owned by checkoutservice (code node)
code node: microservices-demo:src_checkoutservice_main_main (src/checkoutservice/main.go:88)
```

JSON (trimmed):

```json
{
  "query": "src/checkoutservice/main.go",
  "service": "checkoutservice",
  "repo": "microservices-demo",
  "file": "src/checkoutservice/main.go",
  "code_nodes": [
    {
      "id": "microservices-demo:src_checkoutservice_main_init",
      "service": "checkoutservice",
      "repo": "microservices-demo",
      "label": "init()",
      "file": "src/checkoutservice/main.go",
      "line": 52
    }
  ],
  "how": "code graph"
}
```

`how` is `code node`, `code graph` or `service path`. `node` is set when the
query was a code node id; `passages` when docs cite the file. Fails with
`no service or code node owns "X"` when nothing matches.

## mcp

```
crossdep mcp [--db PATH]
```

Serves the queries as read-only MCP tools over standard input and output
until the client disconnects or the process gets an interrupt. The database
must exist. See the [MCP reference](mcp.md).

## version

```
$ crossdep version
crossdep 0.2.1
```

## help

`crossdep`, `crossdep help`, `crossdep -h` and `crossdep --help` print the
usage summary and exit 0.

---

## Input files

| Flag | Format |
|---|---|
| `--config` | YAML: `services` (each `name`, `path`, optional `aliases`) and `ignore` (path globs relative to a root). See `crossdep.example.yaml`. Without the flag, `crossdep.yaml` at the top of the first root is used if present. |
| `--graphify` | A Graphify `graph.json`. A `graphify-out/graph.json` inside a root is read without the flag. Only links that cross services are kept, after dropping links into shared libraries and name-only matches. |
| `--crg` | A code-review-graph `graph.db` (SQLite, opened read-only). A `.code-review-graph/graph.db` inside a root is read without the flag. |
| `--observed` | Either JSON Lines, one object per line: `{"client", "server", "protocol", "calls", "window_start", "window_end", "source"}` (client and server required); or Prometheus text with `traces_service_graph_request_total{client="...",server="...",connection_type="..."} N` lines, as the OpenTelemetry Collector service graph connector exports them. Prometheus lines with a zero count are ignored. |
| `--mentions` | JSON Lines: `{"from", "to", "source", "text"}` (from and to required; text is cut to 200 characters). For exported tickets and wiki pages. |
| `--docs` | A folder written by `crossdep docs`: `<repo>/services/*.md` and, after `crossdep yaml`, `<repo>/crossdeps.yaml`. |

`--graphify`, `--observed` and `--mentions` files go through the same
secret-file check as scanned files (a file named like a secret is refused)
and a size cap. The `--crg` database is opened read-only and immutable.

Examples from `testdata/inputs`:

```
traces_service_graph_request_total{client="web",server="orders",connection_type=""} 1200
```

```json
{"from": "web", "to": "orders", "source": "Checkout architecture (Confluence)", "text": "Checkout page calls the orders API."}
```

## Environment variables

### General

| Variable | Read by | Meaning |
|---|---|---|
| `CROSSDEP_DB` | all commands that take `--db` | Default database path when `--db` is not given. Without it, `crossdep.db` in the current directory. |

### Model provider

Read only by `crossdep docs` (`internal/llm`). No other command calls a model.

| Variable | Meaning |
|---|---|
| `CROSSDEP_LLM` | `anthropic` (default when unset), `bedrock` or `command`. |
| `CROSSDEP_MODEL` | Model id, for example `<model id>`. Required for `anthropic` and `bedrock`; there is no default. Not used by `command`. |
| `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_PROFILE` | For `anthropic`: one of these must be set. The provider SDK reads them. |
| `ANTHROPIC_BASE_URL` | For `anthropic`: send requests to a gateway instead of the default endpoint. Read by the SDK. Still needs one of the three variables above. |
| `AWS_REGION`, the AWS credential chain, or `AWS_BEARER_TOKEN_BEDROCK` | For `bedrock`. Read by the AWS SDK. |
| `CROSSDEP_LLM_COMMAND` | For `command`: a shell command run with `sh -c`. It gets the prompt on standard input (system prompt, a `---` line, then the service text) and must print the answer on standard output. 15 minute timeout per service. |
| `CROSSDEP_EFFORT` | Optional: `low`, `medium`, `high`, `xhigh` or `max`, passed to the provider as the effort setting. |
| `CROSSDEP_MAX_TOKENS` | Optional output cap per answer. Default 32000. An answer that hits the cap fails with a message to raise it or lower `--budget`. |

Without a usable configuration, `docs` fails with:
`no model configured: set CROSSDEP_MODEL plus ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN or ANTHROPIC_PROFILE (ANTHROPIC_BASE_URL for a gateway); or CROSSDEP_LLM=bedrock with AWS credentials; or CROSSDEP_LLM=command with CROSSDEP_LLM_COMMAND`.

### Embeddings

Read by `ingest`, `scan --docs`, `find` and the MCP tool `find_services`
(`internal/embed`). All optional: without an embedder, search is keyword
only.

| Variable | Meaning |
|---|---|
| `CROSSDEP_EMBED` | `hash`: offline embedder (word and word-pair hashing, 512 dimensions; lexical, not semantic; for tests and offline use). `none` or `off`: no embedder even if a URL is set. `http`: use the HTTP embedder (also implied by setting `CROSSDEP_EMBED_URL`). |
| `CROSSDEP_EMBED_URL` | Full URL of an endpoint that accepts `POST {"model": ..., "input": [...]}` and answers `{"data": [{"index", "embedding"}]}`, the common `/v1/embeddings` shape. Texts are sent in batches of 64, with retries on 429 and 5xx. |
| `CROSSDEP_EMBED_MODEL` | Embedding model name sent in the request. Required with the URL. |
| `CROSSDEP_EMBED_KEY` | Optional; sent as `Authorization: Bearer <key>`. |

Vectors are stored per embedder name (`hash-512` or `http:<model>`). Vectors
from different embedders are never compared, so changing the embedder means
running `ingest` again.

### Tests only

`CROSSDEP_REAL_MICROSERVICES_DEMO`, `CROSSDEP_REAL_OTEL_DEMO`,
`CROSSDEP_REAL_TRAIN_TICKET`, `CROSSDEP_REAL_ROBOT_SHOP`,
`CROSSDEP_REAL_PETCLINIC` and `CROSSDEP_REAL_REPORT` are read by the
real-data tests. See [accuracy](../accuracy.md#reproduce-locally).

# Quickstart

This page installs crossdep and walks through a first run on a real
open-source project, Google's
[microservices-demo](https://github.com/GoogleCloudPlatform/microservices-demo)
(the "Online Boutique" shop: twelve services in Go, C#, Node.js, Python and
Java that talk over gRPC). Every output block below was produced by running the
command shown, with some columns and lines trimmed. Your numbers can differ if
the project has changed since commit `d2e4dbdd50de`, the one used here.

For what the columns, evidence kinds and flags mean, see [Concepts](concepts.md).
For every command and flag, see the [CLI reference](reference/cli.md).

## 1. Install

With Go 1.26 or newer:

```sh
go install github.com/vaibhav1805/crossdep/cmd/crossdep@latest
crossdep version
```

```
crossdep 0.2.1
```

You'll see the release you installed. A binary built from a clone shows the
version Go works out from its git tags, with `+dirty` if files were changed.

Or download a binary for your platform from the project's GitHub Releases
page and put it on your `PATH`.

Optional tools used later on this page:

- [Graphviz](https://graphviz.org/) (`dot`) to turn the graph into SVG.
- Python with `graphifyy` and `code-review-graph` to build code graphs.

## 2. Get a repo to scan

```sh
mkdir work && cd work
git clone https://github.com/GoogleCloudPlatform/microservices-demo
```

crossdep only reads the clone. It writes one file, the database, and refuses
to put it inside a scanned repo.

## 3. Scan

```sh
crossdep scan microservices-demo
```

```
scanned 1 root(s): 13 services, 14 nodes, 69 evidence rows, 17 edges (0 flagged)
code graph: 0 code nodes, 40 links from service edges to code
skipped 1 secret-looking file(s) unread
note: code-literals: 52 source files, 0 service addresses found in string literals
note: grpc-stubs: 14 client stubs across services, 20 rpc calls matched to their handlers
database: /tmp/work/crossdep.db
```

What this says:

- **13 services, 14 nodes.** Twelve folders with a build manifest or a
  Dockerfile became services, one more (`opentelemetrycollector`) came from a
  Kubernetes workload, and `redis-cart` is a cache node.
- **69 evidence rows, 17 edges.** Each row is one fact with a file and line.
  Rows about the same pair of nodes are combined into one edge.
- **40 links from service edges to code.** The `grpc-stubs` reader found the
  generated gRPC client and server names in the source and paired rpc calls
  with their handlers. That is tier 2; see step 7.
- **skipped 1 secret-looking file.** Here it is `terraform/terraform.tfvars`.
  Files like `.env`, keys and Terraform variables are never opened.

The database is `./crossdep.db` unless you pass `--db PATH` or set
`CROSSDEP_DB`. Every query below reads it. To scan several repos into one
graph, list them all: `crossdep scan repo-a repo-b repo-c`.

## 4. List services

```sh
crossdep services
```

```
NODE                      KIND     DEPENDS ON  DEPENDENTS  PATH                                             ALIASES
redis-cart                cache    0           1
adservice                 service  0           1           microservices-demo/src/adservice                 grpc:hipstershop.adservice, hipstershop.adservice, microservices-demo…
cartservice               service  1           2           microservices-demo/src/cartservice/src           grpc:hipstershop.cartservice, hipstershop.cartservice, microservices-…
checkoutservice           service  6           1           microservices-demo/src/checkoutservice           github.com/googlecloudplatform/microservices-demo/src/checkoutservice…
frontend                  service  8           1           microservices-demo/src/frontend                  frontend-external, github.com/googlecloudplatform/microservices-demo/…
paymentservice            service  0           1           microservices-demo/src/paymentservice            grpc:hipstershop.paymentservice, hipstershop.paymentservice, microser…
productcatalogservice     service  0           3           microservices-demo/src/productcatalogservice     github.com/googlecloudplatform/microservices-demo/src/productcatalogs…
...
```

`cartservice` lives in `src/cartservice/src`; a folder called `src` takes its
parent's name. The aliases are the other names each service is known by: its
Go module path, its proto service name, its Kubernetes Service names. Any of
them works as a query argument.

Filter by kind with `--kind`:

```sh
crossdep services --kind cache
```

```
NODE        KIND   DEPENDS ON  DEPENDENTS  PATH  ALIASES
redis-cart  cache  0           1
```

## 5. What a service depends on

```sh
crossdep deps checkoutservice
```

```
checkoutservice depends on:
DEPTH  NODE                   KIND     VIA  LINK  EVIDENCE           CONF  FLAGS
1      cartservice            service       grpc  declared,inferred  0.94
1      currencyservice        service       grpc  declared,inferred  0.94
1      emailservice           service       grpc  declared,inferred  0.94
1      paymentservice         service       grpc  declared,inferred  0.94
1      productcatalogservice  service       grpc  declared,inferred  0.94
1      shippingservice        service       grpc  declared,inferred  0.94
```

Each edge here has two independent kinds of evidence: Kubernetes manifests
declare the address (`declared`, 0.80) and the source holds a generated gRPC
client (`inferred`, 0.70). Together they give 1 − (1 − 0.80)(1 − 0.70) = 0.94.

## 6. Who depends on a service (blast radius)

`dependents` walks the graph backwards. `--depth` follows more hops.

```sh
crossdep dependents redis-cart --depth 3
```

```
redis-cart is depended on by:
DEPTH  NODE             KIND     VIA          LINK     EVIDENCE           CONF  FLAGS
1      cartservice      service               cache    declared           0.80
2      checkoutservice  service  cartservice  grpc     declared,inferred  0.94
2      frontend         service  cartservice  grpc     declared,inferred  0.94
3      loadgenerator    service  frontend     network  declared           0.80
```

If `redis-cart` goes down, `cartservice` breaks first, then the two services
that call it, then the load generator that drives the frontend. `VIA` names the
node each hop was reached through. Add `--min-confidence 0.9` to keep only the
strongest edges.

## 7. Look at the evidence behind one edge

```sh
crossdep edge checkoutservice paymentservice
```

```
checkoutservice -> paymentservice  [grpc]  confidence 0.94  evidence: declared,inferred
KIND      LINK  READER      SOURCE                                                           COMMIT/WINDOW  CONF  MATCH  DETAIL
declared  grpc  kubernetes  microservices-demo/kubernetes-manifests/checkoutservice.yaml:62  d2e4dbdd50de   0.80  exact  address in PAYMENT_SERVICE_ADDR
declared  grpc  kubernetes  microservices-demo/kustomize/base/checkoutservice.yaml:62        d2e4dbdd50de   0.80  exact  address in PAYMENT_SERVICE_ADDR
declared  grpc  kubernetes  microservices-demo/release/kubernetes-manifests.yaml:216         d2e4dbdd50de   0.80  exact  address in PAYMENT_SERVICE_ADDR
inferred  grpc  grpc-stubs  microservices-demo/src/checkoutservice/main.go:370               d2e4dbdd50de   0.70  exact  client stub for gRPC service PaymentService
```

Every row names the reader, the file and line, the commit it was read at, and
how the names were matched (`MATCH`). Three manifests saying the same thing
count once: only the best row of each evidence kind adds to the confidence.

`--code` shows tier 2, the code on each side of the edge:

```sh
crossdep edge checkoutservice paymentservice --code
```

```
checkoutservice -> paymentservice: 2 code link(s)
ROLE     CALLER  CALLEE  SEEN AT                          READER
caller   -       -       src/checkoutservice/main.go:370  grpc-stubs
handler  -       -       src/paymentservice/server.js:91  grpc-stubs
```

Without a code graph, crossdep knows the lines but not the functions around
them, so `CALLER` and `CALLEE` are empty. Step 11 fills them in.

## 8. Draw the graph

The output is Mermaid by default, which github.com renders when you paste it into
an issue or a Markdown file; `--format dot` writes Graphviz instead. `--service`
keeps only the edges that touch the named services. Drawn, it looks like this:

```sh
crossdep graph --service checkoutservice
```

![checkoutservice and the six services it calls over gRPC, with frontend calling it](images/checkout-services.svg)

<details>
<summary>The Mermaid text the command prints</summary>

```text
flowchart LR
  n_cartservice["cartservice"]:::service
  n_checkoutservice["checkoutservice"]:::service
  n_currencyservice["currencyservice"]:::service
  n_emailservice["emailservice"]:::service
  n_frontend["frontend"]:::service
  n_paymentservice["paymentservice"]:::service
  n_productcatalogservice["productcatalogservice"]:::service
  n_shippingservice["shippingservice"]:::service
  n_checkoutservice -->|grpc| n_cartservice
  n_checkoutservice -->|grpc| n_currencyservice
  n_checkoutservice -->|grpc| n_emailservice
  n_checkoutservice -->|grpc| n_paymentservice
  n_checkoutservice -->|grpc| n_productcatalogservice
  n_checkoutservice -->|grpc| n_shippingservice
  n_frontend -->|grpc| n_checkoutservice
  classDef service fill:#e8f0fe,stroke:#3367d6,color:#1a1a1a
```

</details>

Arrow styles follow the strongest evidence on the edge: thick for observed,
solid for declared, dotted for inferred or mentioned.

For a picture of the whole system, write DOT and render it with Graphviz:

```sh
crossdep graph --format dot > deps.dot
dot -Tsvg deps.dot -o deps.svg
```

The result for this repo is in [images/microservices-demo.svg](images/microservices-demo.svg).
Databases and caches are drawn as cylinders, brokers as hexagons, topics as
tags and external hosts as ellipses.

## 9. Check for conflicts

```sh
crossdep conflicts
```

```
no conflicts
```

microservices-demo declares everything it calls, and no runtime data or
tickets were given, so no sources disagree. To see what conflicts look like,
scan the fixture bundled in the crossdep repository, which comes with sample
trace and ticket exports:

```sh
crossdep scan testdata/shop --db /tmp/shop.db \
    --graphify testdata/inputs/graphify-graph.json \
    --observed testdata/inputs/observed.prom \
    --mentions testdata/inputs/mentions.jsonl
crossdep conflicts --db /tmp/shop.db
```

```
FLAGS                            FROM       TO              LINK     EVIDENCE                     CONF
undeclared                       inventory  orders          network  observed                     0.90
possibly-dead,unresolved-target  inventory  legacy-catalog  http     declared                     0.65
retiring-mentioned               orders     payments        grpc     observed,declared,mentioned  0.99
```

`undeclared` is traffic nobody wrote down, `possibly-dead` is a declared link
that never showed up in traces, and `retiring-mentioned` is an edge a ticket
says is going away. [Concepts](concepts.md#flags-and-conflicts) lists every
flag.

## 10. JSON for scripts

Every query takes `--json`:

```sh
crossdep deps frontend --json
```

```json
{
  "deps": [
    {
      "node": "adservice",
      "kind": "service",
      "depth": 1,
      "edge_kinds": [
        "grpc"
      ],
      "evidence_kinds": [
        "declared",
        "inferred"
      ],
      "confidence": 0.94
    },
    ...
```

## Optional steps

### 11. Add code graphs for a richer tier 2

crossdep does not parse code. When a repo holds output from
[Graphify](https://github.com/safishamsi/graphify) (`graphify-out/graph.json`)
or [code-review-graph](https://github.com/tirth8205/code-review-graph)
(`.code-review-graph/graph.db`), the scan reads it and ties each code link to
the function that contains it. This is how the project's own real-data tests
build them:

```sh
python -m pip install graphifyy code-review-graph
cd microservices-demo
graphify update . --no-cluster
code-review-graph build
cd ..
```

Both tools write their output inside the repo; crossdep itself still writes
nothing there. If you keep the output elsewhere, pass it with
`--graphify FILE` and `--crg FILE` (both repeatable).

Scan again:

```sh
crossdep scan microservices-demo
```

```
scanned 1 root(s): 13 services, 14 nodes, 69 evidence rows, 17 edges (0 flagged)
code graph: 2508 code nodes, 40 links from service edges to code
skipped 1 secret-looking file(s) unread
note: code-literals: 52 source files, 0 service addresses found in string literals
note: grpc-stubs: 14 client stubs across services, 20 rpc calls matched to their handlers
note: graphify graphify-out/graph.json: 3157 code links, 837 inside known services, 0 across services (0 service pairs); services here talk over the network, not through shared code, so service edges come from contracts, config and code addresses
note: code-review-graph .code-review-graph/graph.db: 1079 code links, 631 inside known services, 0 across services (0 service pairs); services here talk over the network, not through shared code, so service edges come from contracts, config and code addresses
database: /tmp/work/crossdep.db
```

The service graph is the same: these services only reach each other over the
network, which no code graph can see. What changes is tier 2. The rpc calls
and handlers now carry the function that contains them:

```sh
crossdep edge frontend cartservice --code
```

```
frontend -> cartservice: 6 code link(s)
ROLE     CALLER                                  CALLEE                                                                    SEEN AT
caller   .insertCart() (src/frontend/rpc.go:67)  -                                                                         src/frontend/rpc.go:68
caller   .getCart() (src/frontend/rpc.go:57)     -                                                                         src/frontend/rpc.go:58
caller   .emptyCart() (src/frontend/rpc.go:62)   -                                                                         src/frontend/rpc.go:63
handler  -                                       CartService.AddItem() (src/cartservice/src/services/CartService.cs:34)    src/cartservice/src/services/CartService.cs:34
handler  -                                       CartService.GetCart() (src/cartservice/src/services/CartService.cs:40)    src/cartservice/src/services/CartService.cs:40
handler  -                                       CartService.EmptyCart() (src/cartservice/src/services/CartService.cs:45)  src/cartservice/src/services/CartService.cs:45
```

`owner` answers which service a file belongs to:

```sh
crossdep owner src/paymentservice/charge.js
```

```
src/paymentservice/charge.js is owned by paymentservice (code graph)
```

`crossdep graph --code --service checkoutservice --format dot` draws both
tiers; the result is [images/two-tier-checkout.svg](images/two-tier-checkout.svg).

If a scan prints `warning: ... its paths matched no scanned service, check the
scan roots`, the graph's file paths do not point into the repos you scanned,
for example because the graph was built in a clone at another path. Rebuild it
in place or scan the folder it was built in.

### 12. The model pass: structure docs, claims and search

The model pass is optional. A language model reads each service (its docs,
comments, config and code) and writes a structure doc. Every claim in a doc
must quote a file and line; crossdep checks each quote against the text the
model was shown and drops claims whose quotes are not there. Rule-based readers
then check the claims, and the docs become searchable with `find`.
[Concepts](concepts.md#the-model-pass) explains each stage.

The pass sends file text (with secret-looking values replaced by `<redacted>`)
to the model provider you configure. The steps below were not run for this
page, so no output is shown.

**Configure a model.** crossdep reads these environment variables:

| variable | used for |
|---|---|
| `CROSSDEP_LLM` | provider: `anthropic` (default), `bedrock` or `command` |
| `CROSSDEP_MODEL` | the model id, required for `anthropic` and `bedrock`; there is no default |
| `ANTHROPIC_API_KEY` | key for `anthropic`; alternatively `ANTHROPIC_AUTH_TOKEN` or `ANTHROPIC_PROFILE` |
| `ANTHROPIC_BASE_URL` | send requests through a gateway instead of the default endpoint (still needs a key or token) |
| `AWS_REGION` plus the usual AWS credential chain, or `AWS_BEARER_TOKEN_BEDROCK` | credentials for `bedrock` |
| `CROSSDEP_LLM_COMMAND` | for `command`: a shell command that reads the prompt on stdin and prints the answer on stdout (15 minute timeout) |
| `CROSSDEP_EFFORT` | optional for `anthropic` and `bedrock`: `low`, `medium`, `high`, `xhigh` or `max` |
| `CROSSDEP_MAX_TOKENS` | optional output cap for `anthropic` and `bedrock`, default 32000 |

For example:

```sh
export CROSSDEP_MODEL='<model id>'
export ANTHROPIC_API_KEY=...
```

or, to use any other model through a command:

```sh
export CROSSDEP_LLM=command
export CROSSDEP_LLM_COMMAND='<command that reads the prompt on stdin and prints the answer>'
```

**Optional: configure embeddings** for meaning-based search. Without them,
`find` uses keyword search, which needs no setup.

| variable | used for |
|---|---|
| `CROSSDEP_EMBED_URL`, `CROSSDEP_EMBED_MODEL` | an endpoint that speaks the common `/v1/embeddings` JSON shape, and the model to ask it for |
| `CROSSDEP_EMBED_KEY` | bearer key for that endpoint, if it needs one |
| `CROSSDEP_EMBED=hash` | an offline embedder that hashes words and word pairs; lexical, not semantic, but needs no network |
| `CROSSDEP_EMBED=none` | turn embeddings off |

Set the same embedder for the scan or ingest and for `find`: vectors are
stored per embedder and only compared with vectors from the same one.

**Run the four stages.** The docs folder must be outside the scanned repos.

```sh
# 1. one structure doc per service: structure-docs/microservices-demo/services/<service>.md
crossdep docs microservices-demo --out structure-docs

# 2. structure-docs/microservices-demo/crossdeps.yaml, with each claim checked
#    against the rule-based readers run on the repo
crossdep yaml structure-docs --check microservices-demo

# 3. rescan with the claims added and the docs loaded for search
crossdep scan microservices-demo --docs structure-docs

# 4. search the docs
crossdep find "charges credit cards"
crossdep find "stores shopping carts" --mode keyword --limit 3
```

`docs` prints how many docs it wrote, how many claims it kept and how many the
quote check dropped. It skips a service when nothing it reads has changed, and
keeps a doc you edited if you set `generated.edited: true` in its front
matter (`--force` overrides both). Useful flags: `--service NAME` to describe
only some services, `--parallel N` (default 2), `--budget BYTES` (default
150000 bytes of file text per service) and `--graphify graph.json` to read the
code files with the most graph nodes first.

`yaml` prints one row per repo: services, dependencies, how many claims rule
readers back, how many only the model makes, and how many claims the quote
check rejected. Entries you add to `crossdeps.yaml` with `origin: manual` are
kept the next time it is written.

After you edit docs, reload them without a full rescan:

```sh
crossdep ingest --docs structure-docs
```

Claims only the model made show up with the `model-only` flag in
`crossdep conflicts`.

### 13. Connect the MCP server to a coding agent

`crossdep mcp` serves the queries over MCP on stdio. It opens the database
read-only. Most agents take a JSON entry like this; use absolute paths:

```json
{
  "mcpServers": {
    "crossdep": {
      "command": "/absolute/path/to/crossdep",
      "args": ["mcp", "--db", "/absolute/path/to/crossdep.db"]
    }
  }
}
```

To give `find_services` meaning-based search, add the same embedding variables
you used for the scan under an `"env"` key in that entry.

The server offers eight read-only tools: `list_services`, `get_dependencies`,
`get_dependents`, `get_edge_evidence`, `get_edge_code`, `list_conflicts`,
`find_services` and `get_owner`. An agent can then answer questions like "what
breaks if I change the cart service's API?" from the evidence instead of from
guesses. Arguments and results are in the [MCP reference](reference/mcp.md).

## Next

- [Concepts](concepts.md): how evidence is scored, how names are joined, the
  two tiers and the model pass.
- [CLI reference](reference/cli.md) and [MCP reference](reference/mcp.md).
- [Accuracy](accuracy.md): results on real projects.
- [FAQ](faq.md).

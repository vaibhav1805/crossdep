# Concepts

This page explains how crossdep turns files into a dependency graph: what a
node is, where evidence comes from, how confidence is scored, how names are
joined, what the two tiers are, and what the optional model pass adds. For a
hands-on run, start with the [Quickstart](quickstart.md). For commands and
flags, see the [CLI reference](reference/cli.md); for agents, the
[MCP reference](reference/mcp.md).

![crossdep architecture: repos and optional exports feed the readers; the optional model pass writes structure docs and claims that rule readers verify; names are resolved and everything is stored in one SQLite file read by the CLI and the MCP server](images/architecture.svg)

In short:

1. **Scope** walks each scan root read-only and finds the services.
2. **Readers** turn files into evidence rows: "A depends on B, says this file
   at this line".
3. **Resolution** joins the many names a service goes by into one node.
4. **Scoring** combines the rows for each pair of nodes into one edge with a
   confidence and, where sources disagree, flags.
5. Everything goes into one SQLite file. The CLI and the MCP server only read
   it.

## Services and nodes

A **node** is anything a dependency can point at. Its kind is one of:

| kind | what it is | how it is found |
|---|---|---|
| `service` | a deployable unit | a folder with a build manifest or Dockerfile, a Kubernetes workload, a compose service, a contract's owner |
| `database` | a database | a `postgres://`, `mysql://`, `mongodb://` and similar address, a well-known database port (5432, 3306, 27017, 1433, 9042), a database image in compose |
| `cache` | a cache | `redis://` or `memcached://`, ports 6379 and 11211, a Redis, Valkey or Memcached image |
| `broker` | a message broker | `amqp://`, `kafka://`, `nats://`, ports 9092, 5672 and 4222, a Kafka, RabbitMQ, NATS or similar image |
| `topic` | a topic, queue or channel, stored as `topic:<name>` | AsyncAPI channels, config keys such as `ORDERS_TOPIC` |
| `external` | a host outside the scanned repos | a dotted host name, such as `api.example.net`, that matches no known service |

**How services are found.** A folder holding any of `go.mod`,
`package.json`, `pyproject.toml`, `setup.py`, `requirements.txt`, `pom.xml`,
`build.gradle(.kts)`, `Cargo.toml`, `Dockerfile`, `Gemfile`, `composer.json`,
`crossdep.service` or a `.csproj`/`.fsproj` file is a service. It is named
after its folder; a generic folder name (`src`, `app`, `server`, `cmd`, `api`
and a few more) takes its parent's name instead, so `src/cartservice/src`
becomes `cartservice`. A folder holding two or more other services is a
workspace, not a service. Test and generated-code folders (`tests`, `e2e`,
`testdata`, `genproto`, `gen`, `proto`, `pb` and similar) are read but never
become services of their own.

A build file alone does not make something that runs. These folders are
reported as **not services** in the scan report (`not_services` in `--json`)
and get no node:

- test projects: under a test folder at any depth, a folder named like
  `basket.unittests` or `orders-e2e`, or a `.csproj` that references a test SDK;
- a .NET Aspire AppHost (it wires services together; the `aspire` reader reads it);
- .NET class libraries (a `.csproj` with no web SDK and no `Exe` output);
- Maven modules packaged as a `jar` library that other modules in the repo
  depend on and that have no Spring Boot plugin or `main`;
- a Go `tools` module (`//go:build tools`);
- base images: a folder whose name ends in `base` (such as `dockerbase`) and
  whose image other Dockerfiles start `FROM`.

When the layout is not obvious, put a `crossdep.yaml` at the top of the first
scan root (or pass `--config`) to declare services, their paths and aliases,
and globs to ignore. See `crossdep.example.yaml` in the repository.

A node's id is its normalised name. When you scan several repos together,
each repo's files speak about that repo's services first: a compose file in
`platform` that says `orders` means `platform`'s orders, even if `shop` has
an `orders` too. Names that more than one repo uses (often `redis` or
`user`) get ids qualified with the repo, `shop/orders` and
`platform/orders`; names that only one repo uses keep the plain id, so a
workspace without clashes gets the same ids as scanning each repo alone.
Only the target of a link can reach another repo's service, and such an
edge carries the `cross-repo` flag. Compose files made for test runs
(`docker-compose.test.yml`, `compose.e2e.yaml`, `-ci`, `-integration`) are
skipped, and so is code under `example`, `examples`, `sample` and `samples`
folders.

## Evidence rows

Readers never decide identities. Each reader reports raw names and facts, and
each fact that one thing depends on another becomes an **evidence row**:

- `from` and `to`, as the reader saw them, and the nodes they resolved to;
- a **link kind**, the wire when known: `http`, `grpc`, `publish`, `consume`,
  `topic` (direction unknown), `database`, `cache`, `broker`, `code`, or the
  generic `depends`, `network` and `mention`;
- an **evidence kind**: observed, declared, inferred or mentioned (below);
- the reader, the source (file and line, ticket key or trace source), the
  commit or time window, a confidence, how the names were matched, and a
  short detail such as `address in PAYMENT_SERVICE_ADDR`.

`crossdep edge FROM TO` prints every row behind one edge.

## Readers

The readers from `contracts:openapi` to `registry-enums` run on every scan. The code graph readers run when a
graph is found in a scan root or passed with `--graphify` or `--crg`. The rest
run only when you pass their input.

| reader (as shown in `READER`) | reads | evidence | base confidence |
|---|---|---|---|
| `contracts:openapi` | OpenAPI 3 and Swagger 2 files. In the provider's own folder: server hosts become aliases. A copy under `clients/`, `vendor/`, `third_party/`, `external/`, `deps/` or `upstream/`, or one whose `x-service` / `info.x-service-name` names another service, is a dependency on that service. | declared, `http` | 0.85 |
| `contracts:asyncapi` | AsyncAPI 2 and 3: the channels the application sends to and receives from. | declared, `publish` / `consume` to topic nodes | 0.85 |
| `contracts:proto` | `.proto` files: `package.Service` and `grpc:package.Service` become aliases of the service that owns them; a copy in a client folder is a dependency. `grpc.*` and `google.*` packages are ignored. | declared, `grpc` | 0.85 |
| `kubernetes` | Plain manifests (and `helm template` output): workload env values, `configMapKeyRef` and `envFrom` ConfigMaps; Service objects give DNS aliases; `ExternalName` Services point at external hosts. Workloads are Deployment, StatefulSet, DaemonSet, Job, CronJob, Argo Rollout and DeploymentConfig. Files under `templates/` are skipped. | declared | 0.8 |
| `kubernetes:annotation` | The `crossdep.io/depends-on: a, b` annotation on a workload. | declared, `depends` | 0.8 |
| `helm` | `values*.yaml` next to a `Chart.yaml`. In an umbrella chart, each top-level block (`cartService:`) belongs to the matching service; shared settings belong to none. | declared | 0.8 |
| `compose` | `docker-compose*.yml` and `compose*.yml`: `depends_on`, `links`, `environment`; `build` context and `hostname` give aliases; well-known images set the node kind. A `depends_on` counts as a call only when the target is a database, cache or broker, or an environment key names it (`CART_ADDR` for `cart`); otherwise it is kept as a start-order link (below). An address key whose value is set outside the repo (`GRAFANA_HOST: ${GRAFANA_HOST}`) still links to the service it names. `env_file` entries are never opened. | declared | 0.75 (0.4 for start order) |
| `proxy-config` | nginx-style config (`*.conf`, `*.conf.template`, `nginx*`): `proxy_pass`, `grpc_pass` and `upstream` servers that name a known service. | declared | 0.75 |
| `config` | `application*`, `bootstrap*`, `config*`, `settings*` and `appsettings*` files in YAML, JSON or `.properties`. | declared | 0.65 |
| `config:env-template` | Committed env templates: `.env.example`, `.env.sample`, `.env.template`, `.env.dist`, `.env.defaults`, `example.env`. | declared | 0.6 |
| `config:dockerfile` | `ENV` defaults in Dockerfiles. | declared | 0.6 |
| `aspire` | A .NET Aspire AppHost (`DistributedApplication.CreateBuilder`): `AddProject`, `AddRedis`, `AddPostgres`, `AddRabbitMQ` and similar give nodes and aliases; `WithReference`, an endpoint passed to `WithEnvironment`, and resources handed to a gateway become edges. `WaitFor`, parent relationships and callback URLs (keys ending in `Callback` or `Client`) are not calls. | declared | 0.8 |
| `monitoring:grafana`, `monitoring:prometheus` | Grafana datasource provisioning files (Grafana -> Prometheus, Jaeger, OpenSearch and so on) and Prometheus `scrape_configs` targets that name a known service. | declared, `http` | 0.75 |
| `spring-cloud` | `pom.xml` and Gradle files: a Eureka client depends on the repo's one Eureka server folder, a Spring Cloud Config client on its one config server folder. | inferred, `http` | 0.6 |
| `registry-enums` | A shared Java enum whose constants name two or more known services, such as TeaStore's `Service.PERSISTENCE("teastore-persistence")`; each use of a constant in another service's code is a call to that service. | inferred, `network` | 0.6 |
| `code-literals` | Quoted addresses of already-known services in source files: `"http://orders:8080/..."` or `"orders:8080"` (0.6), the default of an address variable such as `getenv("CART_HOST", "cart")` (0.55), or a distinctive bare name such as `"ts-order-service"` (0.45). Test files are skipped. | inferred | 0.45 to 0.6 |
| `grpc-stubs` | The client and server names protoc generates, in source files: a service holding the client stub depends on the one service holding the server base. Also pairs rpc calls with handlers (tier 2). | inferred, `grpc` | 0.7 |
| `graphify` | `graphify-out/graph.json`: code links that cross a service boundary and pass the link checks. | inferred, `code` | 0.6 / 0.45 / 0.25 for EXTRACTED / INFERRED / AMBIGUOUS links |
| `code-review-graph` | `.code-review-graph/graph.db`, opened read-only: the same, from its `CALLS`, `IMPORTS_FROM`, `INHERITS`, `REFERENCES`, `DEPENDS_ON` and `IMPLEMENTS` edges. | inferred, `code` | 0.6 × the edge's own confidence |
| `observed` | `--observed`: JSON Lines of `{client, server, protocol, calls, window_start, window_end}` or a Prometheus dump of `traces_service_graph_request_total`. | observed | 0.9 |
| `mentions` | `--mentions`: JSON Lines of `{from, to, source, text}` exported from tickets or wiki pages. | mentioned, `mention` | 0.3 |
| `crossdeps-model` | `--docs`: claims the model made in `crossdeps.yaml`. | inferred | 0.5 |
| `crossdeps-manual` | `--docs`: entries a person added to `crossdeps.yaml` with `origin: manual`. | declared | 0.8 |

No reader parses program code. `code-literals` and `grpc-stubs` match text
patterns in source files against names the scan already knows; function-level
facts come from Graphify or code-review-graph output. Live trace backends and
ticket systems are not queried; export them to the files above.

Adding a reader means implementing one Go interface in `internal/readers`:
`Name() string` and `Read(ctx, *scope.Scope) (*model.Batch, error)`.

## Evidence kinds and confidence

Each row has one of four evidence kinds, strongest first:

| kind | meaning | from |
|---|---|---|
| observed | traffic was seen | trace service graphs, exported edges |
| declared | config or a contract says so | contracts, Kubernetes, Helm, compose, app config, proxy config, manual entries |
| inferred | code or a model suggests it | code literals, gRPC stubs, code graphs, model claims |
| mentioned | a person wrote it down | exported tickets and wiki pages |

**Combining rows into an edge.** For each pair of nodes, crossdep takes the
best confidence of each evidence kind and combines those with a noisy-OR:

```
confidence = 1 − Π (1 − best_k)      over the kinds present, capped at 0.99
```

Only the best row of each kind counts. Ten manifests that declare the same
address count the same as one; what raises confidence is agreement between
independent kinds of source. In the quickstart, `checkoutservice →
paymentservice` has three Kubernetes rows at 0.80 and one gRPC stub row at
0.70: 1 − (1 − 0.80)(1 − 0.70) = 0.94.

**Penalties for guessed names.** Before rows are combined, a row whose names
were joined by a fuzzy match is multiplied by 0.85, and one joined by an
ambiguous match by 0.7. Each row is also capped at 0.99.

**Async links.** Publishers and consumers link to topic nodes, not to each
other. Queries derive the service-to-service hop (link `async`, the topic in
the `VIA` column); its confidence is the lower of the two edges, and its
evidence and flags are the union of both.

**Link kinds on an edge.** When any row names a protocol, the generic kinds
(`network`, `depends`, `mention`) are hidden from the edge; the rows keep
them.

## Name resolution

The same service shows up as `payments`, `payments-svc`,
`payments.shop.svc.cluster.local`, `payments.v1.PaymentService` or
`app: payments`. Resolution joins all of these to one node, after every
reader has run, so reader order never matters.

**Normalising.** Names are lower-cased, an npm scope is dropped
(`@acme/orders` → `orders`), and `_` and spaces become `-`.

**Aliases** come from many places, each with a strength:

| source | aliases | strength |
|---|---|---|
| the folder | its name, `repo/name` | exact |
| build manifests | Go module path and its last element, `package.json` name, Python project name, Maven `artifactId`, `.csproj` name | strong |
| `crossdep.yaml` | declared aliases | strong |
| Kubernetes | Service `name`, `name.ns`, `name.ns.svc`, `name.ns.svc.cluster.local` (mapped to the workload its selector matches); workload labels `app.kubernetes.io/name`, `app`, `service` | strong |
| compose | the compose service name, when its build context or image ties it to a service folder; `hostname` | strong |
| contracts | OpenAPI server hosts; proto `package.Service` and `grpc:package.Service` | strong |
| contracts | OpenAPI `info.title` | fuzzy |

**DNS forms.** A host is tried most specific first. For
`orders.shop.svc.cluster.local` that is the full name, then `orders.shop`,
then `orders`. StatefulSet pod names (`nacos-0.nacos-headless.ns.svc...`)
also try the headless service and the pod's base name. A two-label name such
as `orders.shop` also tries `orders`, unless the second label looks like a
public top-level domain.

**Matching order.** The strongest alias wins. Two different nodes tied at the
same strength make the match `ambiguous`. If nothing matches, a fuzzy key
strips suffixes such as `-service`, `-svc`, `-api`, `-server`, `-app`,
`-backend` and `-worker`; one fuzzy hit is a `fuzzy` match, several are
`ambiguous`. Two names that both carry different suffixes, such as
`billing-api` and `billing-worker`, are never joined. The match is shown in
the `MATCH` column of `crossdep edge` and lowers the row's confidence as
described above.

**Names that match nothing** become new nodes. A dotted host name with no
in-cluster form becomes an `external` node; anything else becomes a service
node marked as unresolved, and the edge gets the `unresolved-target` flag.

**Config keys and values.** Readers of config pass each key and value through
one analyser:

- Keys that look like secrets (`password`, `secret`, `token`, `api_key`,
  `private_key`, `credential`, `access_key`, `client_id` and similar) are
  ignored, values and all.
- A URL is read for its host only; credentials in it are never kept. The
  scheme sets the link: `http`, `https` and `ws` give `http`; `grpc` and
  `dns:///` give `grpc`; `postgres`, `mysql`, `mongodb` and other database
  schemes give a database; `redis` and `memcached` a cache; `amqp`, `kafka`
  and `nats` a broker. A `jdbc:` prefix is dropped first.
- A bare `host` or `host:port` counts only when the key's last word names an
  address: `ORDERS_ADDR`, `catalogueHost`, `spring.datasource.url`,
  `bootstrap-servers`, `PAYMENT_SERVICE_ADDR`. A well-known port decides the
  kind (5432 database, 6379 cache, 9092 broker, 50051 gRPC); otherwise words
  in the key do (`grpc`, `redis`, `kafka`, `db`).
- Keys with `topic`, `queue`, `channel`, `subject`, `stream` or `exchange`
  name topics. Words such as `publish`, `producer`, `out` or `sink` make it a
  publish link, and `subscribe`, `consumer`, `in` or `source` a consume link.
- `${VAR:-default}` and `${VAR:default}` are read as their default. Values
  that are only a placeholder, local hosts (`localhost`, `127.0.0.1`,
  `*.local`, `example.com`) and IP addresses are ignored.

## The two tiers

The database holds two levels of detail.

- **Tier 1: service edges.** Nodes, evidence rows and scored edges between
  services, databases, caches, brokers, topics and external hosts. This is
  what `deps`, `dependents`, `edge` and `conflicts` show.
- **Tier 2: code.** Code nodes (functions, classes, files) and the code tied
  to each tier 1 edge: the caller on one side and the handler on the other,
  with file and line. This is what `edge --code`, `graph --code` and `owner`
  show.

![Two tiers for checkoutservice in microservices-demo: service edges on top, and inside each service the function that makes the gRPC call and the handler that serves it](images/two-tier-checkout.svg)

Tier 2 rows come from three places:

| source | rows | what they hold |
|---|---|---|
| Graphify, code-review-graph | `code-link` | a code-level link from a function in one service to one in another, up to 25 per service pair |
| `grpc-stubs` | `caller`, `handler` | the rpc call (`.GetCart(`, `.getCart(`) in the client service and the method that handles it in the server service |
| model claims in `crossdeps.yaml` | `caller`, `handler` | the code a structure doc cites for a call, and the handler of the contract it calls |

**Code nodes** come from Graphify's `graph.json` (id `<repo>:<graph id>`, with
label, file and line). A `caller` or `handler` row is placed in the code node
that encloses its line: the node in the same file with the greatest start
line at or before it. Without a code graph, those rows still carry the file
and line, but no function name.

**How `grpc-stubs` pairs calls with handlers.** It reads service and rpc names
from `.proto` files, then looks in each service's source for the names protoc
generates: client stubs such as `NewCartServiceClient(`,
`CartServiceGrpc.newBlockingStub(`, `CartServiceStub(` or
`new CartService.CartServiceClient(`, and server bases such as
`RegisterCartServiceServer(`, `CartServiceServicer`,
`CartServiceImplBase` or `CartService.CartServiceBase`. A proto service
served by exactly one service gets an edge from each service holding its
client. Generated files (`*.pb.go`, `*_pb2_grpc.py`, files with a
"generated by protoc" header and the like) are skipped, because they hold both
names for every service. Inside the client file, the first call of each rpc
is paired with the method that defines it in the server's files (Go, Python,
Java, C#, Node.js, C++ and Rust handler shapes are recognised).

**Link checks on code graphs.** Most links a code graph reports across a
service boundary are not calls between running services. Before a link counts,
it must pass three checks; the scan's `note:` line for each graph counts what
each check set aside:

1. **Shared libraries.** A scanned folder that other services build against
   (a Maven artifact listed in another `pom.xml`, an npm package in another
   `package.json`, a Go module required in another `go.mod`, a crate in
   another `Cargo.toml`) is a library, not a service they call. Links into it
   are kept out of service edges. A folder with its own Dockerfile or
   Containerfile, or one declared in `crossdep.yaml`, is never treated as a
   library.
2. **Non-code files.** A link from or to a file that is not source code, such
   as a README naming another README, is dropped.
3. **Name-only matches.** A graph that resolves calls by name can link
   `TravelService.create` in one service to a class of the same name in
   another. The link is kept only when the caller's source names the callee's
   package or module: its Java or Kotlin package, C# namespace, Go import
   path, Python module or JavaScript/TypeScript import. Other languages, and
   links whose files the graph did not give, are accepted.

When a graph's links all stay inside services, the note says so: services that
talk over the network leave no trace in a code graph, and their edges come from
contracts, config and source addresses instead. When none of a graph's paths
fall inside a scanned service, the scan prints a warning to check the roots.

## Flags and conflicts

Flags mark edges where sources disagree or where identity is unsure.
`crossdep conflicts` lists flagged edges, most important first;
`--flag NAME` keeps one flag.

| flag | set when |
|---|---|
| `undeclared` | there is observed evidence but no declared or inferred evidence |
| `possibly-dead` | there is declared or inferred evidence (beyond code links and mentions) to a service, the caller appears as a client in the runtime data, but this edge was never observed |
| `retiring-mentioned` | a mention's text talks about retiring, decommissioning, deprecating, sunsetting, removing or shutting down |
| `no-known-producer` | a service consumes a topic nobody is known to publish |
| `no-known-consumer` | a service publishes a topic nobody is known to consume |
| `ambiguous-alias` | at least one row's names were matched ambiguously |
| `unresolved-target` | the target is a service name that matched nothing known |
| `model-only` | the only reader behind the edge is `crossdeps-model` |
| `mentioned-only` | the only evidence is mentions |
| `fuzzy-match` | at least one row's names were matched fuzzily (and none ambiguously) |
| `cross-repo` | the caller's repo has no service of that name, so the target is another scanned repo's service |
| `start-order` | the only evidence is a compose `depends_on` that nothing else backs, so it may only order startup |

Start-order edges are stored but hidden from `deps`, `dependents`, `graph`,
`services` counts and `conflicts`. Pass `--start-order` to any query to show
them, or `conflicts --flag start-order` to list them.

`possibly-dead` needs runtime data: it is only set for callers that the
`--observed` input covers.

## The model pass

The model pass is optional and runs in three commands. Everything before it
works without a model.

![The model pass: crossdep docs writes structure docs from the scanned repo, crossdep yaml turns them into crossdeps.yaml claims that rule readers check, and crossdep scan --docs loads the claims and the docs into crossdep.db](images/model-pass.svg)

**Stage 1: `crossdep docs ROOT... --out DIR`.** For each service, crossdep
picks files up to a budget (150,000 bytes by default): README first, then
other docs, contracts, manifests, config, code (ranked by Graphify node count
when `--graphify` is given) and tests. Secret files are never read, and
secret-looking values in what is read (token shapes, credentials in URLs,
values under secret-looking keys) are replaced with `<redacted>` before the
model sees them. The model answers with a JSON description of the service:
summary, architecture, what it provides, what it calls, publishes, consumes
and stores, deployment, config keys, owners and open questions.

Every claim must cite a file, a line range and an exact quote. crossdep checks
each quote against the text the model was shown, ignoring case and
whitespace. A quote found within three lines of the cited range is kept; one
found elsewhere in the file has its lines corrected; quotes that cannot be
found are dropped. A claim left with no quote is moved to a `rejected` list
with the reason. The doc is
written to `DIR/<repo>/services/<service>.md`: YAML front matter holds the
facts, and a Markdown body renders them for people. An `index.md` per repo
lists the services.

A rerun skips a service whose inputs have not changed, and keeps any doc whose
front matter has `generated.edited: true`. `--force` regenerates both.

**Stage 2: `crossdep yaml DIR [--check ROOT...]`.** Builds one
`DIR/<repo>/crossdeps.yaml` from the docs' front matter (never from code):
each service with its aliases, what it provides, and its dependencies with
their evidence and the code that makes the call. Entries you add with
`origin: manual` are kept on the next run and win over a model entry for the
same target and kind.

With `--check`, crossdep runs the rule-based readers on the repos into a
temporary database (without the claims, so the model never backs itself) and
writes a `check` block on every dependency:

- `backed_by`: the evidence kind and reader of each rule-based row behind the
  same edge, such as `declared/kubernetes` or `inferred/grpc-stubs`;
- `confidence` and `flags` of that edge;
- `resolved_to`: the node the target resolved to.

A claim no rule reader backs gets the flag `model-only` (manual entries are
not flagged), and one whose target resolves to nothing gets
`unresolved-target`.

**Stage 3: `crossdep scan ROOT... --docs DIR`.** The scan adds the claims as
evidence rows: model claims as `inferred` at 0.5 (reader `crossdeps-model`),
manual entries as `declared` at 0.8 (reader `crossdeps-manual`). They combine
with the rule-based rows like any other evidence, so a model claim adds
nothing to an edge that already has inferred evidence at 0.5 or more, and an
edge that only
the model reports is flagged `model-only` in `crossdep conflicts`. A claim
whose target matches no service is matched to the service that provides the
contract it names, when exactly one does.

## Doc ingestion and search

`scan --docs DIR` and `ingest --docs DIR` load the structure docs into the
database for search. `ingest` updates an existing database in place.

- Each doc body is split into passages, one per `## ` section, cut at line
  breaks when a section passes 1,800 bytes. File-and-line citations in a
  passage are recorded and linked to the code nodes that hold them.
- Unchanged docs are left alone, changed docs are replaced and docs that are
  gone are removed. A doc whose service matches no node is still searchable
  and is reported.
- With an embedder configured, passages without a vector get one. Vectors are
  stored per embedder name, and a rescan reuses the vectors of unchanged
  passages.

`crossdep find QUERY` (and the MCP tool `find_services`) returns services
ranked by their matching passages, each with up to three passages and the
evidence they cite.

| mode | how it ranks |
|---|---|
| `keyword` | SQLite FTS5 with BM25, headings weighted twice the text |
| `semantic` | cosine similarity between the query's vector and each passage's vector |
| `hybrid` (default) | both rankings fused with reciprocal rank fusion |

Without an embedder, or without vectors from the configured one, `hybrid`
falls back to `keyword` and says so; `semantic` returns an error. The
`CROSSDEP_EMBED=hash` embedder works offline but matches shared words and word
pairs, so it is lexical, not semantic.

## Safety

- **Read-only over scanned repos.** Scanned trees are only ever read. The scan refuses a `--db` path inside a scan root,
  and `docs` refuses an output folder inside one. Symbolic links are not
  followed, files over 2 MiB are not loaded, and folders such as `.git`,
  `node_modules`, `vendor`, `dist`, `build` and `target` are skipped. git is
  only asked for `rev-parse HEAD` and `status`. code-review-graph databases
  are opened read-only.
- **Read-only queries.** Every query and the MCP server open the database
  read-only. Only `scan` (which replaces the file, and refuses to overwrite a
  file that is not a crossdep database) and `ingest` write to it.
- **Secret files are never opened.** `.env` and `*.env` files, keys and
  certificates (`.pem`, `.key`, `.p12`, `.jks`, `.crt` and similar),
  `id_rsa`-style files, `.npmrc`, `.pypirc`, `.netrc`, credentials files,
  Terraform state and variables (`.tfstate`, `.tfvars`) and any file with
  `secret` in its name are skipped unread. Committed templates
  (`.env.example`, `.env.sample`, `.env.template`) are read. The scan prints
  how many files it skipped.
- **Secret values are dropped.** Kubernetes `Secret`, `SealedSecret`,
  `ExternalSecret` and `SecretProviderClass` objects and `secretKeyRef` values
  are never read. Helm values under keys containing `secret`, and any config
  value under a secret-looking key, are ignored. Credentials in URLs are
  stripped before anything is stored.
- **The model pass sends text out.** `crossdep docs` sends the selected file
  text, with secret-looking values redacted, to the model provider you
  configure. Nothing else in crossdep calls a model. Embeddings, when
  configured, send passages of the structure docs, and `find` queries, to the
  embedding endpoint.
- **A known limit.** Some projects keep plain service addresses in a committed
  `.env`. crossdep still skips it, so those links have to come from compose,
  manifests or code.

See also the [FAQ](faq.md) and the [accuracy results](accuracy.md) on real
projects.

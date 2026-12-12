# FAQ

Short answers, with pointers to the [CLI reference](reference/cli.md),
[MCP reference](reference/mcp.md) and [concepts](concepts.md).

- [Does crossdep run my code?](#does-crossdep-run-my-code)
- [Does it send my code anywhere?](#does-it-send-my-code-anywhere)
- [What does it write, and where?](#what-does-it-write-and-where)
- [Which languages and formats does it support?](#which-languages-and-formats-does-it-support)
- [One monorepo or many repos?](#one-monorepo-or-many-repos)
- [Do I need the model pass?](#do-i-need-the-model-pass)
- [Why does an edge have low confidence?](#why-does-an-edge-have-low-confidence)
- [What do "conflicts" mean?](#what-do-conflicts-mean)
- [Why does the code graph report "0 across services"?](#why-does-the-code-graph-report-0-across-services)
- [A dependency I know about is missing. Why?](#a-dependency-i-know-about-is-missing-why)
- [How is this different from a tracing or service-mesh map?](#how-is-this-different-from-a-tracing-or-service-mesh-map)
- [How do I add a reader?](#how-do-i-add-a-reader)
- [Can I run it in CI?](#can-i-run-it-in-ci)
- [How accurate is it?](#how-accurate-is-it)

## Does crossdep run my code?

No. crossdep reads files. It does not build, import, execute or load
anything from the repos it scans. The only process it starts inside a scanned
repo is `git`, for `rev-parse HEAD` and `status`, to record which commit the
evidence came from.

Two readers look at source files, and both only match text:
`code-literals` looks for quoted service addresses (`"http://cart:7070"`,
`getServiceUrl("ts-seat-service")`) that match names the other readers
already found, and `grpc-stubs` looks for the class and function names that
gRPC code generators produce. Function-level code facts come from code
graphs you build yourself with Graphify or code-review-graph; crossdep reads
their output files.

The one exception is a command you configure yourself:
`CROSSDEP_LLM=command` runs `CROSSDEP_LLM_COMMAND` during `crossdep docs`.

## Does it send my code anywhere?

`scan`, all queries and the MCP server make no network calls unless you
configure an embeddings endpoint (see below).

The optional model pass, `crossdep docs`, sends files to the model provider
**you** configure (`CROSSDEP_LLM`: the provider's API, a gateway via
`ANTHROPIC_BASE_URL`, Amazon Bedrock, or a local command). For each service
it sends the list of its file names, the names of the other services, and the
text of a selection of its files, up to `--budget` bytes (150,000 by default).
Before anything is sent:

- **Secret files are never opened.** From `internal/scope`: `.env` and
  `*.env` files (but `.env.example`, `.sample`, `.template`, `.dist`,
  `.defaults` are read), files ending `.pem`, `.key`, `.p12`, `.pfx`, `.jks`,
  `.keystore`, `.crt`, `.cer`, `.der`, `.gpg`, `.asc`, `.kdbx`, `.tfstate`,
  `.tfvars`, SSH keys (`id_rsa*`, `id_ed25519*`, `id_ecdsa*`), `.npmrc`,
  `.pypirc`, `.netrc`, `credentials`, `credentials.json`, and any file with
  `secret` in its name.
- **Secret values are masked in the files that are sent.** From
  `internal/describe`: values of secret-looking keys, credentials inside
  URLs, and common token shapes (cloud access keys, source-host tokens,
  chat-app tokens, `sk-` style API keys, JWTs, private key headers) are
  replaced with `<redacted>`, and the prompt tells the model never to copy
  configuration values. This masking is pattern-based: a secret in an
  unusual shape under an innocent key name can still get through, so keep
  secrets out of committed files as usual.
- Lock files, binaries, images, archives, minified files and generated
  protobuf stubs are not sent.

If you configure an embeddings endpoint (`CROSSDEP_EMBED_URL`), the passages
of the structure docs are sent to it by `ingest` and `scan --docs`, and the
search text is sent by `find` and `find_services`. `CROSSDEP_EMBED=hash`
embeds locally with no network.

## What does it write, and where?

- `scan` writes one SQLite file: `--db`, else `$CROSSDEP_DB`, else
  `crossdep.db` in the current directory. It replaces an older crossdep
  database at that path and refuses to overwrite any other file.
- `docs` writes Markdown files under `--out`; `yaml` writes
  `crossdeps.yaml` files into that same folder; `ingest` updates the
  database.
- Nothing is ever written inside a scanned repo. `scan` refuses a `--db`
  path inside a scan root, and `docs` refuses an `--out` folder inside one.

## Which languages and formats does it support?

Most evidence comes from files that are the same in every language:

| Reader | Reads |
|---|---|
| `contracts` | OpenAPI 3, AsyncAPI 2 and 3, `.proto` service definitions |
| `kubernetes` | Deployments, StatefulSets, Jobs, Rollouts (env), ConfigMaps, Services (DNS aliases), ExternalName, the `crossdep.io/depends-on` annotation (comma-separated names) |
| `helm` | `values*.yaml` next to `Chart.yaml`, including umbrella charts |
| `compose` | `docker-compose*.yml`: `depends_on`, `links`, environment, build context |
| `config` | env templates (`.env.example` and similar), `application*`, `bootstrap*`, `config*`, `settings*`, `appsettings*` in YAML, JSON or properties, `ENV` lines in Dockerfiles |

Source-text readers:

- `code-literals` reads `.go`, `.java`, `.kt`, `.scala`, `.py`, `.js`,
  `.mjs`, `.ts`, `.tsx`, `.cs`, `.rb`, `.php`, `.rs`, `.cpp`, `.cc`, `.c`,
  `.h`, `.hpp`, `.ex`, `.exs`, `.erl`, `.clj`, `.swift`, `.dart`, `.lua`.
  Test and mock files are skipped. It also reads `proxy_pass`,
  `grpc_pass` and upstream `server` lines in nginx-style `.conf` and
  `.conf.template` files.
- `grpc-stubs` recognises the generated client and server names for Go
  (`NewCartServiceClient`, `RegisterCartServiceServer`), Python
  (`CartServiceStub`, `CartServiceServicer`), Java
  (`CartServiceGrpc.newBlockingStub`, `CartServiceImplBase`), C#
  (`new CartService.CartServiceClient`, `CartService.CartServiceBase`) and
  Node (`CartService.service`).

Service folders are found by these files: `go.mod`, `package.json`,
`pyproject.toml`, `setup.py`, `requirements.txt`, `pom.xml`, `build.gradle`,
`build.gradle.kts`, `Cargo.toml`, `Dockerfile`, `Gemfile`, `composer.json`,
`*.csproj`, `*.fsproj`, or an empty `crossdep.service` file you add. When the
layout does not make service boundaries clear, declare them in
`crossdep.yaml` (see `crossdep.example.yaml`).

Tier 2 (function-level) code depends on what Graphify or code-review-graph
support for your language.

## One monorepo or many repos?

Both. `crossdep scan` takes any number of roots and builds one graph:

```
crossdep scan ~/src/platform ~/src/payments ~/src/web --db estate.db
```

Each service is named after its folder, and also gets its repo-qualified
name (`payments/ledger`) and its manifest name as aliases. If two repos have
a service with the same name, both are kept, under the repo-qualified name,
and each repo's config and code resolve to its own one first. A bare name
that several repos share (`crossdep deps user`) is an error that lists the
qualified names to pick from. In a monorepo, a folder that contains two or more
services is treated as a workspace, not a service. Test and generated-code
folders (`tests`, `e2e`, `gen`, `genproto` and so on) are read but never
become services.

Cross-repo links are found the same way as in-repo links: by matching the
names in config, contracts and code to the services found in all roots,
after the caller's own repo. They carry the `cross-repo` flag. A bare name
in code (not an address) and a gRPC stub only match inside their own repo.
So scan together the repos whose links you want to see.

## Do I need the model pass?

No. `scan` alone uses rule-based readers and needs no credentials. The
[accuracy results](accuracy.md) are from `scan` without the model pass.

The model pass (`docs`, then `yaml`, then `scan --docs`) adds two things:
structure docs per service that `find` and `find_services` can search, and
model-written dependency claims with quoted evidence. Those claims score as
`inferred` and carry the `model-only` flag when no rule-based reader backs
them, so they never outrank a manifest or a trace.

## Why does an edge have low confidence?

Confidence comes from the kinds of evidence behind the edge, not the number
of rows. Each reader gives its rows a base confidence (for example a
Kubernetes manifest 0.8, a contract 0.85, compose 0.75, app config 0.65, an
observed trace 0.9, a ticket 0.3). An edge takes the best row of each
evidence kind (observed, declared, inferred, mentioned) and combines them as
`1 - (1 - c1)(1 - c2)...`, capped at 0.99. Ten config files saying the same
thing count once; a config file plus a trace count twice.

So an edge is low when:

- **only one weak kind backs it.** A service name quoted in source code
  scores 0.45, because a string can sit in dead code or a comment:

  ```
  $ crossdep edge ts-preserve-service ts-seat-service --db train-ticket.db
  ts-preserve-service -> ts-seat-service  [network]  confidence 0.45  evidence: inferred
  KIND      LINK     READER         SOURCE                                                    ...  CONF  MATCH  DETAIL
  inferred  network  code-literals  train-ticket/ts-preserve-service/src/main/java/preserve/service/PreserveServiceImpl.java:277  ...  0.45  exact  literal "ts-seat-service"
  ```

- **the name match was a guess.** A fuzzy match multiplies the row's
  confidence by 0.85, an ambiguous one by 0.7, and the edge is flagged
  `fuzzy-match` or `ambiguous-alias`.
- **only a person's note backs it** (`mentioned-only`, 0.3).

Run `crossdep edge FROM TO` to see every row. To raise confidence, add an
independent source: declare the dependency in a manifest or contract, add a
`crossdep.io/depends-on` annotation, or pass a trace export with
`--observed`.

## What do "conflicts" mean?

A conflict is an edge with a flag: the sources disagree, or crossdep is not
sure who the edge points at. `crossdep conflicts` lists them, most important
first:

| Flag | Meaning |
|---|---|
| `undeclared` | seen in traffic, but no config, contract or code says so |
| `possibly-dead` | declared or in code, the caller is traced, yet no traffic was seen |
| `retiring-mentioned` | a ticket or page talks about retiring, deprecating or removing it |
| `no-known-producer`, `no-known-consumer` | a topic with only one side |
| `ambiguous-alias` | the name matched several nodes |
| `unresolved-target` | the target matches no known service |
| `model-only` | only the model pass claims it |
| `mentioned-only` | only a ticket or page says it exists |
| `fuzzy-match` | the name join was approximate |
| `cross-repo` | the link goes to a service in another scanned repo |

`undeclared` and `possibly-dead` only appear when you pass runtime data with
`--observed`. "No conflicts" on a scan without runtime data or tickets means
the static sources agree, not that the graph is complete. See
[concepts](concepts.md) for more.

## Why does the code graph report "0 across services"?

After a scan, a `note:` line says what each code graph held, for example
`graphify graph.json: N code links, N inside known services, 0 across
services (0 service pairs); services here talk over the network, not through
shared code, ...`.

That is the normal result for microservices. Code graphs see calls inside a
process: a function calling a function. Services call each other over the
network through HTTP, gRPC or a broker, so there is no code-level link from
one service's function to another's. Those edges come from contracts,
manifests, config and addresses in source text. The code graph is still
used: it gives the tier 2 nodes (the function that makes the call and the
one that handles it) that `edge --code` and `get_edge_code` show.

crossdep also drops code links that do not mean a runtime dependency: links
into a shared library that never runs on its own, matches made only by name
without an import, and links from documentation files.

If the note says `0 inside known services`, that is different: the graph's
file paths matched no scanned service. Check that you scanned the root the
graph was built in.

## A dependency I know about is missing. Why?

Common causes:

- **The caller or callee is in a repo you did not scan.** Scan them together.
- **The address lives only in a secret file.** A committed `.env` is skipped
  on purpose, so links that are only written there are not seen. The
  OpenTelemetry demo keeps service addresses in its `.env`; crossdep gets
  those links from compose and code instead.
- **The address is built at runtime** (from several variables, a service
  registry, or a database). Static reading cannot see it; pass a trace export
  with `--observed`.
- **A topic exists only in code.** If no contract or config names it, there
  may be nothing to link producers and consumers.
- **The name did not resolve.** Check `crossdep conflicts --flag
  unresolved-target` and add aliases in `crossdep.yaml`.

Treat an empty answer as "nothing found in the scanned inputs", not "no
dependency".

## How is this different from a tracing or service-mesh map?

A tracing or mesh map shows calls that happened while it was watching.
crossdep reads what is written down: contracts, manifests, config, code
addresses and tickets. That means it:

- works before anything is deployed, and on code paths that rarely run;
- keeps the file, line and commit for every edge;
- shows links that are declared but never called, and links in repos that are
  not deployed where your tracing runs.

It does not see links that are only made at runtime. The two combine:
export your tracing service graph (the OpenTelemetry Collector's
`traces_service_graph_request_total` metric, or JSON Lines of client/server
pairs) and pass it with `--observed`. Observed rows become the strongest
evidence kind, and comparing them with the static sources produces the
`undeclared` and `possibly-dead` flags. Live queries to tracing backends are
not implemented yet (the `TraceSource` interface is a stub); use a file.

## How do I add a reader?

A reader is one Go type in `internal/readers` that implements:

```go
type Reader interface {
	Name() string
	Read(ctx context.Context, sc *scope.Scope) (*model.Batch, error)
}
```

1. Walk `sc.Files`, read with `sc.Read(f)` (it refuses secret files and
   oversized files), and find the owning service with `sc.Owner(f.Abs)`.
2. Return a `model.Batch` of `Evidence` rows: raw `From` and `To` names (do
   not resolve them; the store does that after every reader has run), an
   `EdgeKind` (`http`, `grpc`, `publish`, `consume`, `database`, `cache`,
   `broker`, `depends`, `network`, ...), an evidence `Kind` (`declared`,
   `inferred` and so on), `Reader`, `Source`, `Line`, `Commit`,
   `Confidence` and a short `Detail`. You can also add `Services`, `Aliases`,
   `Notes` and `Warnings`.
3. Register it in `Default()` in `internal/readers/reader.go`, or in
   `collect()` in `cmd/crossdep/stages.go` if it needs an input file flag.
4. Add tests next to the others in `internal/readers`, including malformed
   and empty input.

Keep readers read-only and never store a value from a secret-looking key;
`internal/resolve` has helpers for analysing config values.

## Can I run it in CI?

Yes. `scan` needs no network and no credentials, and only reads the
checkout. A few patterns:

```sh
# Build the graph and keep it as an artifact.
crossdep scan . --db "$RUNNER_TEMP/deps.db"

# Fail the job if traffic shows links nobody declared.
crossdep conflicts --flag undeclared --json --db "$RUNNER_TEMP/deps.db" \
  | jq -e '(. // []) | length == 0'

# In a pull request, list who depends on the service it changes.
crossdep dependents payments --depth 2 --db "$RUNNER_TEMP/deps.db"

# Publish a diagram.
crossdep graph --db "$RUNNER_TEMP/deps.db" > deps.mmd
```

crossdep exits 0 when it finds conflicts or no results, so use `--json` and a
filter to turn findings into a failing step. The `--db` path must be outside
the checkout. The `docs` step needs model credentials, so run it in CI only
if you want to send files to your provider from there.

The project's own `.github/workflows/real-data.yml` is a working example: it
scans seven pinned repos, checks the results and writes a table to the job
summary.

## How accurate is it?

On seven public demo systems at pinned commits, six score 1.00 recall and
precision. The OpenTelemetry demo scores 0.93 recall: two addresses are set
only in its `.env` file, which crossdep never reads. No unexpected edge was
found from the services whose dependencies were fully listed. Those are well-documented demos; real estates will score
lower. See [accuracy](accuracy.md) for the method, the numbers and the
limits.

## Why doesn't a compose `depends_on` show up as a dependency?

`depends_on` tells compose what to start first. Many projects list services
there that they never call, so crossdep counts it as a call only when
something else backs it: the target is a database, cache or broker, or an
environment key of the service names the target. The rest are kept as
`start-order` edges and hidden from queries. Run a query with
`--start-order`, or `crossdep conflicts --flag start-order`, to see them.

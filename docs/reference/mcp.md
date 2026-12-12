# MCP reference

`crossdep mcp` serves the dependency graph to coding agents and other MCP
clients. It exposes eight tools. All of them are read-only: the database is
opened read-only, and every tool carries the MCP `readOnlyHint: true`
annotation, so clients that respect annotations can allow them without
asking each time.

This page is written from `internal/mcpserver/server.go`. The example
answers were taken from a running server over the microservices-demo
database used in [accuracy testing](../accuracy.md).

## Start the server

```
crossdep mcp --db /path/to/crossdep.db
```

- Transport: stdio. The client starts the process and talks JSON-RPC over
  its standard input and output. The server runs until the client
  disconnects or the process is interrupted.
- The database must already exist (`crossdep scan` first). Without `--db`,
  the server uses `$CROSSDEP_DB`, then `crossdep.db` in its working
  directory. Pass an absolute path: clients often start servers from a
  different directory.
- Server name `crossdep`, version as printed by `crossdep version`.
- `find_services` reads the embedding settings (`CROSSDEP_EMBED`,
  `CROSSDEP_EMBED_URL`, `CROSSDEP_EMBED_MODEL`, `CROSSDEP_EMBED_KEY`) from the
  server's environment. Set them in the client config if you want meaning-based
  search; without them it uses keyword search. See
  [environment variables](cli.md#embeddings).
- Rescanning replaces the database file. Restart the server after a scan so
  it reads the new file.

## Client configuration

Most MCP clients take a JSON block of this shape. Check your client's
documentation for the file name and the top-level key.

```json
{
  "mcpServers": {
    "crossdep": {
      "command": "/usr/local/bin/crossdep",
      "args": ["mcp", "--db", "/home/me/crossdep/estate.db"]
    }
  }
}
```

With meaning-based search through an embeddings endpoint:

```json
{
  "mcpServers": {
    "crossdep": {
      "command": "/usr/local/bin/crossdep",
      "args": ["mcp", "--db", "/home/me/crossdep/estate.db"],
      "env": {
        "CROSSDEP_EMBED_URL": "http://localhost:11434/v1/embeddings",
        "CROSSDEP_EMBED_MODEL": "<model id>"
      }
    }
  }
}
```

The passages must have been embedded with the same embedder (`crossdep ingest`
with the same settings) for semantic search to be used.

## Tools

| Tool | Question it answers | CLI equivalent |
|---|---|---|
| [`list_services`](#list_services) | What nodes exist? | `crossdep services` |
| [`get_dependencies`](#get_dependencies) | What does X depend on? | `crossdep deps` |
| [`get_dependents`](#get_dependents) | Who depends on X (blast radius)? | `crossdep dependents` |
| [`get_edge_evidence`](#get_edge_evidence) | Why do we think X depends on Y? | `crossdep edge` |
| [`get_edge_code`](#get_edge_code) | Which code makes and serves the call from X to Y? | `crossdep edge --code` |
| [`list_conflicts`](#list_conflicts) | Where do the sources disagree? | `crossdep conflicts` |
| [`find_services`](#find_services) | Which service does this job? | `crossdep find` |
| [`get_owner`](#get_owner) | Which service owns this file or function? | `crossdep owner` |

Every tool returns one text content block holding indented JSON. The JSON
has the same shape as the CLI's `--json` output, documented in the
[CLI reference](cli.md); the differences are noted below. On failure (an
unknown name, no edge between two nodes, no docs loaded) the result has
`isError: true` and the text is the error message.

Wherever a tool takes a service name, any alias works: the node id, a
repo-qualified name, a Kubernetes Service DNS name, a host, a gRPC service
name or a topic name.

### list_services

List known services and other nodes (databases, caches, brokers, topics,
external hosts) with their aliases and edge counts.

| Input | Type | Required | Meaning |
|---|---|---|---|
| `kind` | string | no | `service`, `database`, `cache`, `broker`, `topic` or `external`; empty for all |

Returns a list of `{id, kind, path, repo, commit, origin, aliases, dependents, dependencies}`.

### get_dependencies

What a service depends on: direct edges, plus the producers of topics it
consumes (those hops have `via` set to the topic and `edge_kinds: ["async"]`).

| Input | Type | Required | Meaning |
|---|---|---|---|
| `service` | string | yes | service name or any alias |
| `depth` | integer | no | hops to follow (default 1) |
| `min_confidence` | number | no | drop edges below this confidence (0 to 1) |

Returns `{"service": <resolved id>, "dependencies": [Hop...]}`. Note the key
is `dependencies`, where `crossdep deps --json` uses `deps`.

### get_dependents

Who depends on a service: direct callers, plus consumers of topics it
publishes. Use `depth` greater than 1 for transitive impact.

| Input | Type | Required | Meaning |
|---|---|---|---|
| `service` | string | yes | service name or any alias |
| `depth` | integer | no | hops to follow (default 1) |
| `min_confidence` | number | no | drop edges below this confidence (0 to 1) |

Returns `{"service": <resolved id>, "dependents": [Hop...]}`.

Example call and answer:

```json
{"name": "get_dependents", "arguments": {"service": "cartservice"}}
```

```json
{
  "dependents": [
    {
      "node": "checkoutservice",
      "kind": "service",
      "depth": 1,
      "edge_kinds": ["grpc"],
      "evidence_kinds": ["declared", "inferred"],
      "confidence": 0.94
    },
    {
      "node": "frontend",
      "kind": "service",
      "depth": 1,
      "edge_kinds": ["grpc"],
      "evidence_kinds": ["declared", "inferred"],
      "confidence": 0.94
    }
  ],
  "service": "cartservice"
}
```

A Hop has `node`, `kind`, `depth`, `edge_kinds`, `evidence_kinds`,
`confidence`, and when set, `via` (the topic for async links, or the hop it
came through at depth 2 and more) and `flags`.

### get_edge_evidence

One edge with every piece of evidence behind it: evidence kind, reader, file
and line or ticket, commit, time window, confidence, and how the names were
matched.

| Input | Type | Required | Meaning |
|---|---|---|---|
| `from` | string | yes | depending service |
| `to` | string | yes | service, topic, database or host depended on |

Returns `{"edge": Edge, "evidence": [EvidenceRow...]}` (shape under
[`crossdep edge`](cli.md#edge)).

Example of a failed call:

```json
{"name": "get_edge_evidence", "arguments": {"from": "frontend", "to": "nosuch"}}
```

```json
{"content": [{"type": "text", "text": "no service or node matches \"nosuch\""}], "isError": true}
```

### get_edge_code

The code behind a service edge: the calling function in one service and the
handler in the other (tier 2 code-graph nodes with file and line), and
code-graph links that cross the two services.

| Input | Type | Required | Meaning |
|---|---|---|---|
| `from` | string | yes | depending service |
| `to` | string | yes | service, topic, database or host depended on |

Returns `{"from": id, "to": id, "code": [CodeLink...]}` (shape under
[`crossdep edge --code`](cli.md#edge---code)). When nothing links code to the
edge, `code` is `null`; that is not an error.

### list_conflicts

Edges where sources disagree or identity is unsure: `undeclared`,
`possibly-dead`, `retiring-mentioned`, `no-known-producer`,
`no-known-consumer`, `ambiguous-alias`, `unresolved-target`, `model-only`,
`mentioned-only`, `fuzzy-match`, `cross-repo`. Most important first.

| Input | Type | Required | Meaning |
|---|---|---|---|
| `flag` | string | no | only edges with this flag |

Returns a list of Edge objects with `flags`. An empty result is JSON `null`.

### find_services

Find services by what they do, from their structure docs (summary, APIs, data
stores, config, architecture). Needs docs loaded with `crossdep ingest` or
`crossdep scan --docs`; otherwise it returns an error saying so.

| Input | Type | Required | Meaning |
|---|---|---|---|
| `query` | string | yes | what the service does or holds, in plain words, for example "charges credit cards" |
| `mode` | string | no | `keyword`, `semantic` or `hybrid` (default `hybrid`; falls back to keyword without an embedder) |
| `limit` | integer | no | services to return (default 5) |

Returns `{query, mode, note, services: [{service, in_graph, score, passages: [...]}]}`
(shape under [`crossdep find`](cli.md#find)).

### get_owner

Which service owns a file or code node, the code nodes in that file, and doc
passages that cite it.

| Input | Type | Required | Meaning |
|---|---|---|---|
| `target` | string | yes | a file path (`repo/path` or repo-relative) or a code node id from the code graph |

Returns `{query, service, repo, file, node, code_nodes, passages, how}`
(shape under [`crossdep owner`](cli.md#owner)).

## Using the tools from a coding agent

The tools answer questions an agent should ask before it changes code that
other services rely on. Some patterns that work:

- **Before changing or removing an API, a field, a topic or a queue,** call
  `get_dependents` on the service (use `depth: 2` for transitive impact).
  Every node listed may break. Then call `get_edge_code` for each direct
  dependent to find the calling code, and `get_edge_evidence` to see the
  contract or config that declares the link.
- **When you are inside an unfamiliar file,** call `get_owner` with its path
  to learn which service you are in, then `get_dependencies` and
  `get_dependents` for that service.
- **When the task names a capability, not a service** ("the service that
  sends receipts"), call `find_services`, then check the result with
  `get_dependencies`.
- **Weigh the answer by its evidence.** An edge with `observed` or
  `declared` evidence and confidence near 0.9 is well supported. An edge
  with only `inferred` or `mentioned` evidence, or a `fuzzy-match`,
  `ambiguous-alias` or `model-only` flag, is a lead to verify in code, not a
  fact. Say which in your answer.
- **Do not treat an empty result as proof of no dependency.** crossdep only
  knows what its inputs show: a caller in a repo that was not scanned, or a
  link made only at runtime and never exported, will not appear. Report
  "no dependents found in the scanned repos", not "no dependents".
- **Use `list_conflicts` in reviews.** `undeclared` (seen at runtime, not in
  config or code) and `possibly-dead` (declared but never seen while the
  caller was traced) are the edges most worth a human look.
- **Use `min_confidence` to cut noise** on large estates. For example,
  `min_confidence: 0.5` drops edges whose only evidence is a bare service
  name quoted in source code (scored 0.45 by the `code-literals` reader).

A short instruction you can put in an agent's project notes:

```
Before changing a public API, message schema, topic or database table, call
the crossdep tool get_dependents for the owning service (depth 2) and list
the affected services and the evidence for each in your plan.
```

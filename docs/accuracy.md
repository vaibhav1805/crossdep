# Accuracy

How well does `crossdep scan` find the dependencies a system really has? This
page describes how that is measured, what the current numbers are, and what
they do not tell you.

All numbers here come from `crossdep scan` alone: the rule-based readers,
with no model pass and no runtime data. The test code is
`cmd/crossdep/accuracy_test.go`, the expected edges are in
`testdata/real/*.yaml`, and CI runs it in `.github/workflows/real-data.yml`.

## Method

### Seven public systems at pinned commits

| Repository | Commit | Clone path variable |
|---|---|---|
| [GoogleCloudPlatform/microservices-demo](https://github.com/GoogleCloudPlatform/microservices-demo) | `d2e4dbdd50def1eb3afd8a73e0900628fd95fa53` | `CROSSDEP_REAL_MICROSERVICES_DEMO` |
| [open-telemetry/opentelemetry-demo](https://github.com/open-telemetry/opentelemetry-demo) | `bc82e79f8e7224c4604e9f6bf1df2d81cd471d73` | `CROSSDEP_REAL_OTEL_DEMO` |
| [instana/robot-shop](https://github.com/instana/robot-shop) | `55292e2199f2fb00a165b1f7d3045fe7f8922038` | `CROSSDEP_REAL_ROBOT_SHOP` |
| [spring-petclinic/spring-petclinic-microservices](https://github.com/spring-petclinic/spring-petclinic-microservices) | `13ada3ceb08d51569ce8a0fbb20f34ca64a6ef8c` | `CROSSDEP_REAL_PETCLINIC` |
| [FudanSELab/train-ticket](https://github.com/FudanSELab/train-ticket) | `313886e99befb94be6cd45f085c98e0019f59829` | `CROSSDEP_REAL_TRAIN_TICKET` |
| [DescartesResearch/TeaStore](https://github.com/DescartesResearch/TeaStore) | `34b37f7e7be433ce72d5f9455e66922a13116749` | `CROSSDEP_REAL_TEASTORE` |
| [dotnet/eShop](https://github.com/dotnet/eShop) | `f75cb1d7f56b6a65dbe0eb578a3e8317a542d6bd` | `CROSSDEP_REAL_ESHOP` |

Pinning the commits means a change in the numbers comes from a change in
crossdep, not in the repos. Together the seven mix languages (Go, Java,
Python, Node, C# and others) and ways of declaring links: Kubernetes
manifests, Helm charts, compose files, gRPC contracts, Spring config, Spring
Cloud discovery, nginx proxy config, a .NET Aspire AppHost, a shared registry
enum (TeaStore) and service addresses written in code.

### Truth files

Each repo has a truth file in `testdata/real/<repo>.yaml`, written by hand
from the project's own README and architecture pages, its compose files and
manifests, and its code. Each file names its sources in a header comment.

```yaml
repo: instana/robot-shop
commit: 55292e2199f2fb00a165b1f7d3045fe7f8922038
env: CROSSDEP_REAL_ROBOT_SHOP
complete: [web, cart, catalogue, user, payment, shipping, ratings, dispatch]
edges:
  - web -> cart
  - cart -> redis
  - payment -> rabbitmq
  # ...
min_recall: 0.95
min_precision: 0.95
```

| Field | Meaning |
|---|---|
| `edges` | Expected edges, `from -> to`, using crossdep's node ids. |
| `complete` | Services whose outgoing edges are **all** listed in `edges`. |
| `ignore_targets` | Infrastructure targets left out on purpose, such as the telemetry collector, feature-flag service and trace UI in the OpenTelemetry demo, or the `nacos` registry in train-ticket. Every service talks to them and the projects' own diagrams do not draw them. |
| `min_recall`, `min_precision` | Thresholds below which the test fails: 0.95 recall for microservices-demo, robot-shop, TeaStore and eShop, 0.9 for the others. |

The train-ticket truth file covers a sample of seven services out of the
dozens in the repo. The other six aim to cover the services their projects
document, but in every file only the services in `complete` are judged for
precision.

### Scores

The test scans the clone and reads every edge from the `edges` table,
leaving out start-order links (a compose `depends_on` that nothing else
backs), as every query does by default.

- **Recall** = expected edges found / expected edges. Every edge in
  `edges` counts.
- **Precision** = found edges that are expected / found edges that are
  judged. An edge is judged only if it starts at a service listed in
  `complete` and its target is not in `ignore_targets`. Edges from other
  services are not counted either way, because the truth file does not say
  what they should be.

`TestScore` in the same file checks this arithmetic on a small hand-made
case, so the reported numbers mean what they say.

### CI

`.github/workflows/real-data.yml` runs on pull requests, pushes to `main`,
weekly and on demand. It:

1. clones the seven repos at the pinned commits;
2. installs Graphify and code-review-graph and builds a code graph in each
   clone (code-only builds that call no model; a failure is reported as a
   warning and the run goes on, because a scan must also work without code
   graphs);
3. runs `go test -count=1 -run Real -v ./cmd/crossdep/`, which runs
   `TestRealAccuracy` and the per-repo checks in `realrepo_test.go`;
4. writes the accuracy table (repo, edges found, expected, recall,
   precision, missed edges) to the job summary;
5. scans each repo again with the built binary and appends the scan report
   and `crossdep services` output to the job summary.

## Results

At the pinned commits:

| Repository | Edges found | Expected | Judged for precision | Recall | Precision |
|---|---|---|---|---|---|
| GoogleCloudPlatform/microservices-demo | 17 | 17 | 17 | 1.00 | 1.00 |
| open-telemetry/opentelemetry-demo | 62 | 30 | 21 | 0.93 | 1.00 |
| instana/robot-shop | 20 | 20 | 19 | 1.00 | 1.00 |
| spring-petclinic/spring-petclinic-microservices | 25 | 18 | 18 | 1.00 | 1.00 |
| FudanSELab/train-ticket | 193 | 34 | 34 | 1.00 | 1.00 |
| DescartesResearch/TeaStore | 18 | 18 | 18 | 1.00 | 1.00 |
| dotnet/eShop | 26 | 25 | 25 | 1.00 | 1.00 |

"Edges found" is every edge in the database, including edges to databases,
caches, brokers and infrastructure, and edges from services the truth file
does not cover. "Judged for precision" is the subset that the precision
score looks at.

The two OpenTelemetry edges missed are `frontend-proxy -> load-generator` and
`mcp -> frontend`. Both addresses are set only in the demo's `.env` file,
which crossdep never reads because `.env` files can hold secrets. The truth
file keeps them so the gap stays visible. Earlier versions of this table
scored 1.00 on that repo because they counted every compose `depends_on` as a
call; the truth file now follows the project's architecture page and code,
and edges such as `agent -> product-catalog` that exist only as start order
were taken out.

The graph crossdep draws for robot-shop (`crossdep graph --format dot`,
rendered with Graphviz by `scripts/render-diagrams.sh`):

![robot-shop dependency graph drawn by crossdep](images/robot-shop.svg)

### Independent checks

Two further checks compare crossdep with lists extracted separately, not
from the truth files. They are not part of CI.

- **train-ticket.** A list of 148 service links was extracted separately
  from the project's code and config. crossdep found all 148 (recall 1.00).
  It also found 3 edges outside the truth set:
  `ts-gateway-service -> ts-travel2-service`, a notification service ->
  `smtp.163.com`, and `ts-travel2-service ->` its MySQL database. All three
  come from the services' own `application.yml`: a gateway route, the mail
  host (`spring.mail.host`) and the datasource URL.
- **opentelemetry-demo.** crossdep matched 35 of 35 `depends_on` edges in the
  project's compose file, leaving out infrastructure targets.

## Limits

Read these numbers with the following in mind.

- **These are demo systems.** Each was built to show how microservices fit
  together. They have READMEs with architecture diagrams, consistent naming,
  compose files and manifests that spell out every address. Your estate will
  have older services, inconsistent names, addresses assembled at runtime and
  repos nobody has opened in years. Expect lower recall there.
- **The truth was written from the same kind of sources crossdep reads.**
  The truth files come from each project's README, compose files, manifests
  and code. A dependency that none of those mention, such as one only visible
  in production traffic, is in neither the truth file nor the results. These
  numbers say crossdep reads the documented structure faithfully; they do not
  say the documented structure is the whole truth. Use `--observed` with a
  trace export to test that.
- **Precision depends on which services are marked complete.** Only edges
  from `complete` services are judged. In the OpenTelemetry demo 21 of 62
  found edges are judged; in train-ticket 34 of 193. Unexpected edges from
  other services would not lower the score. The independent train-ticket
  check above is a partial answer for that repo.
- **Ignored targets are a choice.** Leaving out telemetry and registry
  targets matches how the projects draw themselves, but those edges are real,
  and crossdep reports them.
- **Edge identity only.** The score checks that `from -> to` exists. It does
  not check the link kind (`grpc`, `http`, ...), the confidence value or the
  line numbers in the evidence.
- **The thresholds are not 1.00.** The test passes at 0.9 or 0.95, so a
  small regression can pass CI. The job summary prints the actual numbers and
  the missed edges on every run.
- **Code graphs are optional.** CI builds Graphify and code-review-graph
  output in the clones. On these systems services talk over the network, so
  the code graphs add tier 2 code to edges rather than new service edges.

## Reproduce locally

You need Go (see `go.mod` for the version), git, and the clones. Graphify
and code-review-graph are optional.

```sh
mkdir -p ~/clones && cd ~/clones
fetch() { # url sha dir
  git init -q "$3"
  git -C "$3" remote add origin "$1"
  git -C "$3" fetch -q --depth 1 origin "$2"
  git -C "$3" checkout -q FETCH_HEAD
}
fetch https://github.com/GoogleCloudPlatform/microservices-demo d2e4dbdd50def1eb3afd8a73e0900628fd95fa53 microservices-demo
fetch https://github.com/open-telemetry/opentelemetry-demo bc82e79f8e7224c4604e9f6bf1df2d81cd471d73 opentelemetry-demo
fetch https://github.com/FudanSELab/train-ticket 313886e99befb94be6cd45f085c98e0019f59829 train-ticket
fetch https://github.com/instana/robot-shop 55292e2199f2fb00a165b1f7d3045fe7f8922038 robot-shop
fetch https://github.com/spring-petclinic/spring-petclinic-microservices 13ada3ceb08d51569ce8a0fbb20f34ca64a6ef8c spring-petclinic-microservices
fetch https://github.com/DescartesResearch/TeaStore 34b37f7e7be433ce72d5f9455e66922a13116749 TeaStore
fetch https://github.com/dotnet/eShop f75cb1d7f56b6a65dbe0eb578a3e8317a542d6bd eShop
```

Then, from the crossdep checkout:

```sh
export CROSSDEP_REAL_MICROSERVICES_DEMO=~/clones/microservices-demo
export CROSSDEP_REAL_OTEL_DEMO=~/clones/opentelemetry-demo
export CROSSDEP_REAL_TRAIN_TICKET=~/clones/train-ticket
export CROSSDEP_REAL_ROBOT_SHOP=~/clones/robot-shop
export CROSSDEP_REAL_PETCLINIC=~/clones/spring-petclinic-microservices
export CROSSDEP_REAL_TEASTORE=~/clones/TeaStore
export CROSSDEP_REAL_ESHOP=~/clones/eShop
export CROSSDEP_REAL_REPORT=/tmp/accuracy.md   # optional: one table row per repo

go test -count=1 -v ./cmd/crossdep -run TestRealAccuracy
cat /tmp/accuracy.md
```

Each repo is a subtest; a repo whose variable is unset is skipped, so you can
set only the ones you cloned. The `-v` log shows, per repo, the edge count,
recall, precision, missed edges and found edges that are not in the expected
list. `CROSSDEP_REAL_REPORT` appends rows of the form
`| repo | found | expected | recall | precision | missed |`; delete the file
between runs. Use `-run Real` to also run the per-repo checks in
`realrepo_test.go`.

To look at a result yourself, scan a clone and query it:

```sh
go build -o crossdep ./cmd/crossdep
./crossdep scan ~/clones/robot-shop --db /tmp/robot-shop.db
./crossdep deps web --db /tmp/robot-shop.db
./crossdep graph --format dot --db /tmp/robot-shop.db | dot -Tsvg -o robot-shop.svg
```

To add a system, add a truth file to `testdata/real/` with `repo`, `commit`,
`env`, `complete`, `edges`, `min_recall` and `min_precision` (and
`ignore_targets` if needed), and add the clone to the workflow.

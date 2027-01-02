# README.md — the documents for the LLM and maintainers

The documents under `doc/llm/` are the design the code follows, written for
the LLM and for maintainers; where every markdown file lives and who may
name whom is `layout.md`, Human docs and LLM docs.

## What each document owns

Read [`core_glossary.md`](../human/core_glossary.md) first: the core words
in plain language. `glossary.md` defines the full vocabulary the documents
use. Then read [`scope.md`](../human/scope.md): what dnv promises, the data
loss it accepts, what it does not do, and every known limit of dnv beyond
the test suites and the enforced sizes, with its state. It owns the
promise, the accepted loss and the state of each limit; a design doc
states a limit's mechanism. A change that fixes a known limit, finds a new
one or moves one to another state edits `scope.md`, and the design doc
that states the limit's mechanism, in the same change; no lint checks this.
Then read `architecture.md`, the design as a whole: the object model,
the device stacks, naming, the etcd data model, allocation, common
validation, the `Gateway` API contract, the agent and worker contracts, the
procedures that span components and the design decisions. The other
documents each own a part:

- `gateway.md` — `dnv-gateway`: how it carries out each RPC.
- `dnv-worker.md` — `dnv-worker` and the `etcdutil` and `model` packages.
- `dnagent.md` — `dnv-agent`: the mechanism both roles share, the command with its node check and gather, and the dn role's package.
- `cnagent.md` — the cn role of `dnv-agent`: its package, its flags and its test hooks.
- `cdc.md` — `dnv-cdc`: the discovery service and its etcd watcher.
- `dnvctl.md` — `dnvctl`: invocation, the command tree, output and errors.
- `log.md` — the JSON logging and the trace id every binary shares.
- `grpc.md` — the gRPC interceptors every dnv connection and server chains, the message limit every one sets, and the keepalive of the worker's agent connections.
- `osclient.md` — the `OsClient`, the one path to the operating system.
- `dataplane.md` — the contract between the Go programs and `dnv_tgt`, the SPDK process of a node's data plane: the process model, its unit, start-up configs and node preparation, its two builds, the client `agent/tgt` and its error classes, the checks an agent makes at connect, the probe RPC, the names of the SPDK objects, the failover timers, and the fake `dnv_tgt`, the conformance suite, the lane harness and the data plane's lab, the agents' suite on the full stack; it points into `dataplane/` for what runs inside `dnv_tgt`.
- `layout.md` — the directory tree, the dependency rules, protobuf generation, and where the documents live.
- `dependencies.md` — the direct module dependencies and why each is allowed.
- `csi.md` — dnv-csi, the CSI driver for Kubernetes, and its suite.

## The integration suites

The integration suites drive real binaries over ssh, one script under
`integtest/` each: the worker, gateway and dnvctl suites on one server as a
plain user, and every suite that starts `dnv_tgt` on the lane, each role of
it a set of processes there (`layout.md`, Directory tree). What a suite
proves, its topology and its cleanup are its document's:

- `integtest/e2e_test.sh`, with its parts under `integtest/e2e/` — `e2e_integtest.md`
- `integtest/worker_test.sh` — `dnv-worker.md`, Integration test plan
- `integtest/gateway_test.sh` — `gateway.md`, Integration test plan
- `integtest/cdc_test.sh` — `cdc.md`, Integration test plan
- `integtest/dnvctl_test.sh` — `dnvctl.md`, Integration test plan
- `integtest/csi_test.sh` — `csi.md`, Integration test plan
- `integtest/tutorial_test.sh` — `tutorial_integtest.md`
- `integtest/tgtconform/run_lane.sh` — `dataplane.md`, Conformance suite
- `integtest/dn_smoke.sh` — `dnagent.md`, Integration test plan
- `integtest/cn_smoke.sh` — `cnagent.md`, Integration test plan
- `integtest/nodecheck_lane.sh` — `dnagent.md`, Integration test plan

`integtest/runner.sh` runs the suites one after another, as listed in its
configuration, `integtest/runner-lane.conf`, which runs the Go-driven
suites on the lane, the conformance suite, the agent smokes and the node
check's lane test among them, on the guests its command line gives, and
ends with a summary of every run (`layout.md`, Directory tree). A suite that
starts `dnv_tgt` runs it on the lane, the one test machine SPDK programs run
on, through `integtest/lanelib.sh` (`dataplane.md`, The lane harness), and
the cdc, end-to-end, Kubernetes and tutorial suites run there in the lane
mode of `integtest/lanesuite.sh` (`layout.md`, Directory tree).

## Build and test

The build and test entry points are the `Makefile` targets; what each does
is the `Makefile` row of `layout.md`, Directory tree. `make test` runs
`go test ./doclint/` with every other test. The hosted CI,
`.github/workflows/ci.yml`, runs the gates every change passes and checks
that two release builds give one checksum (the `.github/` row of
`layout.md`, Directory tree); `make test-race` runs outside it, and a test
that fails now and then has its line in `integtest/flakes.txt`.

## Rules for docs and code comments

- The LLM docs under `doc/llm/` are the high-level guide the code follows;
  the code is the source of truth for every detail. The rules of this list
  are the LLM docs'; a human doc, `README.md` at the root or a file under
  `doc/human/`, is bound by `layout.md`, Human docs and LLM docs, alone.
- An LLM doc states only the current design, in present tense: roles,
  contracts, invariants, orderings and gates, and each decision with its
  reason. No history: no dates, no amendment or change logs, no "was",
  "previously", "amended" or "now".
- An LLM doc never restates what the code holds: no constant values, no
  line numbers, no signatures, no flag, test or log-record tables, no
  step-by-step test choreography, no copied source. It names a code
  identifier only if it exists in the tree.
- Every rule has exactly one owner doc. A component doc owns its component's
  behaviour; `architecture.md` owns the object model, naming but for the
  names of the objects dnv makes in `dnv_tgt` (`dataplane.md` DP21), the
  etcd data model, allocation, validation and the procedures that span
  components. Any other doc cites the rule and never restates it.
- Rule ids (SH5, GW6, [D3]) are permanent: never renumbered; a new rule
  takes the next free number; a deleted id is retired forever. An id
  belongs to its doc, so `CM1` of `cdc.md` and `CM1` of `gateway.md` are
  different rules: a bare id cites the doc it stands in or, in code, the doc
  of the code's component ([D] ids are `architecture.md`'s wherever they
  stand), and every other citation names the doc. Headings are unnumbered,
  and nothing cites a section number, in a doc or a code comment.
- A citation is the doc's bare name with a rule id or a heading text, as in
  "`gateway.md` GW6" or "`architecture.md`, System overview", never a path
  and never a line number; the bold lead-in of a paragraph under the heading
  may follow the heading text. A code comment or a message names code by
  identifier, as in "CheckRoundCtx (agent/agent.go)", and carries no date
  and no citation of a note kept outside the repository.
- A change that alters a rule edits the owning doc in the same change and
  explains the change in the commit message, never in the doc.
- Undecided ideas and inconsistency lists live in `tmp_doc/`, which is
  untracked, never under `doc/`.
- `glossary.md` defines the project vocabulary; an LLM doc uses its terms
  and adds a term there when it needs a new one.
- `go test ./doclint/`, which `make test` also runs, holds the docs, the
  root README and the citations, pointers and dates of the code to these
  rules, and passes before a change is done.

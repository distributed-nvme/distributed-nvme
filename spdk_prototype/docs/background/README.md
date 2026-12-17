# Background: dnv's `main` branch

This folder holds a digest of dnv's `main` branch for whoever works on the SPDK data plane in
this repository folder, person or LLM. It says what the kernel data plane on `main` does today,
what is meant to replace what, and where to look on `main` when the digest is not enough. It
saves reading main's documents under `doc/` before starting: about 4.2 MB, of which the design
documents under `doc/llm/` are about 3.3 MB and the human docs under `doc/human/` about 0.9 MB.

| File | What it holds |
|---|---|
| [dnv_main_digest.md](dnv_main_digest.md) | The digest: what dnv is, its object model, the kernel data plane, the seam an SPDK back end replaces, the kernel-to-SPDK mapping, where this folder's pieces fit, the words, and a pointer table into `main` |
| `README.md` | This file: what the digest is and how to follow its pointers |

## Which `main` it describes

The digest describes `main` at commit `cd4e841b3f12b8cbbd1b958b056a2a2b44f3fd38` (committed on
2026-12-02). Every statement in it was checked against that commit. It is written in its own
words; it copies no file of `main`, and quotes only a few words where the exact wording matters.

**`main` moves on; the digest does not.** Nothing keeps the two in step. Before you rely on a
detail for a design decision or for code, read it on `main` itself, at the pinned commit and at
the current tip, and look for a change in between:

```
git log --oneline cd4e841b3f12b8cbbd1b958b056a2a2b44f3fd38..origin/main -- <path>
```

The SPDK side is this folder's own, and the digest points into it without restating it: the
decisions in force, each with its reason, are [../DECISIONS.md](../DECISIONS.md); how the prototype
gives each feature of `main`'s kernel data plane again, or which accepted difference replaces it,
is [../fullstack/FEATURE_MAP.md](../fullstack/FEATURE_MAP.md) with
[../fullstack/PARITY.md](../fullstack/PARITY.md); what is still open is
[../../open_questions.md](../../open_questions.md).

## How to read a pointer

The digest cites documents the way `main` cites its design documents (main's documentation
rules, in the document `doc/llm/README.md` on `main`):

- a document's bare name and a heading text: "`architecture.md`, Data-plane device stacks";
- a document's bare name and a rule id: "`cnagent.md` CN12", "`dnagent.md` DN10",
  "`dnv-worker.md` RW24";
- an id in brackets, which always belongs to `architecture.md`, Recorded design decisions:
  "[D16]".

Where the document is clear from the text around it, the digest gives a rule id alone, and
only for the prefixes that stand in one document on `main`: CN in `cnagent.md`; DN and SH in
`dnagent.md`; RW, AR and HL in `dnv-worker.md`. A prefix is not unique in general: CM, for
one, numbers the command rules of `dnagent.md`, `dnv-worker.md`, `gateway.md` and `cdc.md`
each from CM1. The digest names CM rules only together with their document.

Code it names by identifier and the file's bare name: "`OsClient` (`osclient.go`)". That form
is the digest's own. `main`'s rule for a code comment names the identifier with the file's path
in the repository, as in "ProbeSubsystem (agent/nvmet.go)"; the digest keeps every path for
section 8 instead.

A pointer never carries a line number: lines move with every change, headings and rule ids do
not (main's rule ids are permanent and never renumbered). Section 8 of the digest gives the full
path of each document and file once, as `main:<path>`. Only `scope.md` numbers its headings:
most of them start with their section number as part of their text, for example "3. The
promise: one pool never reads another pool's bytes", and the digest cites such a heading with
its number. The other documents under `doc/human/`, and the design documents under
`doc/llm/`, have unnumbered headings.

To follow a pointer from a clone of this repository:

1. Make sure the clone has `main`. A clone that took every branch has `origin/main` already; a
   clone of one branch does not:

   ```
   git rev-parse --verify -q origin/main >/dev/null || git fetch origin main:refs/remotes/origin/main
   ```

   A clone whose `origin` has no `main` (a fork, or a clone made from a bundle) fetches it from
   the project's public repository instead; this changes no remote:

   ```
   git fetch https://github.com/distributed-nvme/distributed-nvme.git main:refs/remotes/origin/main
   ```

2. Choose the version to read: the commit the digest describes, or today's tip.

   ```
   ref=cd4e841b3f12b8cbbd1b958b056a2a2b44f3fd38      # or: ref=origin/main
   git show "$ref:doc/llm/architecture.md" | less
   ```

3. Find the heading or the rule (`git grep` prints a line number; it is for your terminal only
   and differs between versions), then print the section from its heading to the next heading
   of the same level:

   ```
   git grep -n -E '^#+ Data-plane device stacks' "$ref" -- doc/llm/architecture.md
   git grep -n '^CN12\.' "$ref" -- doc/llm/cnagent.md
   git grep -n -F '**[D16]' "$ref" -- doc/llm/architecture.md
   git show "$ref:doc/llm/architecture.md" | sed -n '/^## Data-plane device stacks/,/^## /p'
   ```

   A list of a document's headings: `git grep -n '^#' "$ref" -- doc/llm/architecture.md`.
   Rule ids stand at the start of a line, followed by a full stop (`CN12.`, `DN10.`, `SH20.`,
   `RW24.`, `AR8.`); a decision starts a bullet (`* **[D16] ...`).

4. Code is read the same way: `git show "$ref:common/osclient.go"`, or
   `git grep -n 'type OsClient interface' "$ref" -- common/`.

The same files can be read in a browser on the project's public repository, at
`https://github.com/distributed-nvme/distributed-nvme/blob/cd4e841b3f12b8cbbd1b958b056a2a2b44f3fd38/<path>`.

## Where it can be wrong

The digest was checked statement by statement against the commit above. The places where
`main`'s own documents disagree with each other (the "spare leg" of its core glossary among them)
are reported in the digest's section 7.3, not resolved. If you find a statement in the digest
that `main` at the pinned commit does not support, correct the digest in its own commit and say
which document and heading showed the error.

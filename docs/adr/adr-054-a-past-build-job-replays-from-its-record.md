---
summary: internal/replay.Record keeps what a past build job's session needs to run again — its repository, base commit, prompt, environment and the diff it produced. replay.Run checks the repository out fresh at the record's base commit, runs a Session on the record's prompt and environment alone (nothing of the node's own), and compares the resulting diff to the record's. It calls no push, hand_back or meshapi Finish/HandBack, and mints no relay credential: a replay only reports whether a session would do the same thing again. `mesh node replay <record.json>` (internal/commands/nodereplay.go) is the CLI path, on a one-shot `claude -p` session with no MCP servers.
status: accepted
---

# ADR-054: A past build job replays from its record

2026-11-29. Mesh v1. Applies to `internal/replay` (record.go, replay.go)
and `internal/commands/nodereplay.go`.

## Context

A build job's session is non-deterministic: the same brief, run again,
may or may not reach the same diff. When a job's own result is in
question — did this change really follow from this prompt, on this
base, or did something else about the run (a stale cache, a leaked
credential, a different model) produce it — the only way to tell is to
run the same session again, on the same inputs, somewhere nobody can
mistake for the job itself: no push reaches the real branch, no finish
or hand-back reaches Mesh, and no credential the original job held is
anywhere near it.

`internal/replay` is that sandbox: given what a build job did (its
`Record`), it runs a session again and reports how the two diffs
compare. It is a diagnostic, not a node path — nothing in the node's own
lease loop calls it; `mesh node replay` is an operator's own command.

## Decision

**`Record` is the whole of what a replay needs**, kept once (by whatever
wrote the job's own record) and read again to replay it:

- `Repo`: the git repository the job ran against, a local path a
  replay can check out from with no network and no credential — a
  clone or mirror already on disk, never a vendor URL.
- `BaseSHA`: the commit the job's own workspace was checked out at.
- `Prompt`: the session's first message.
- `Env`: the session's own `KEY=VALUE` environment entries, exactly as
  the job's session held them.
- `Diff`: the job's own diff — `git diff --cached <BaseSHA>` once its
  session ended and every change (staged, unstaged and untracked) had
  been added to the index.

**`replay.Run` makes a fresh sandbox, runs a `Session`, and compares.**
Given a `Record` and a `workdir`:

1. It clones `Repo` into `workdir` (`git clone --no-local`, local disk
   to local disk, no network) and checks it out detached at `BaseSHA`.
2. It runs the given `Session` on a `Spec` naming that sandbox
   workspace, the record's `Prompt`, and `Env` — the record's own
   entries, nothing merged in from the node's process. A `Session` is
   one method, `Run(ctx, Spec) error`: it edits the workspace's files,
   the way a past build job's session would, and answers only whether
   it ran to its end.
3. It adds everything in the sandbox to the index (`git add -A`) and
   diffs the index against `BaseSHA` — the same shape `Record.Diff` was
   taken in — and answers a `Report{Matched, Diff}`: `Matched` is
   whether the two diffs are byte-equal; `Diff` is the replay's own
   (the record's, when `Matched`).

**A replay reaches no push, hand_back, finish or relay credential.** A
`Session`'s `Spec` carries no MCP servers and no vendor token: the
real-session implementation `mesh node replay` runs
(`claudeReplaySession`, `internal/commands/nodereplay.go`) starts
`claude -p` with no `--mcp-config` at all, so none of the node's own
tools — `push`, `hand_back`, `progress`, `run_suite`, `apply_onto`,
`result` (`internal/nodetools`) — is reachable from inside the
replayed session, and `replay.Run` itself calls none of `internal/
meshapi`'s `Finish` or `HandBack` either: it only reports. This is
unlike every other session this node runs (ADR-038, ADR-041, ADR-044),
which always reach at least the node's own tools through the lease's
sessionproxy; a replay reaches none of them, by construction, because
nothing wires its `Spec` to any MCP server.

**A replay's environment is the record's alone**, not a merge with the
node's own process environment (contrast `harness.SessionEnviron`,
which a live lease's session runs on: the node's own `environ`, minus
what the job unsets, plus the job's own `Env`). `Spec.Env` is exactly
`Record.Env`, copied once; nothing of the node's own variables — a
planted secret in the node's process, a stray credential on the
operator's shell — ever reaches a replayed session or appears in its
`Report`, because nothing of the node's own ever becomes part of
`Spec.Env` to begin with.

**`mesh node replay <record.json>`** (`internal/commands/
nodereplay.go`) is the CLI path: it reads a `Record` from the named
JSON file, makes a temporary `workdir` (removed once the command
returns), and runs it through `replay.Run` on a one-shot `claude -p`
session (`claudeReplaySession`, `internal/harness/session.Start`, no
`--mcp-config`). It prints `matched: …` or `diverged: …` with the
replay's own diff.

## Consequences

- A replay never touches the job's real branch, Mesh's own record of
  the job, or any credential the job held: it is safe to run against a
  production job's record from an operator's own machine.
- `Record.Env` must be complete for a meaningful replay: a job whose
  session needed a variable replay's own record omits will fail or
  diverge for a reason that has nothing to do with the job's own
  determinism. Keeping `Record.Env` is the recording side's
  responsibility; `internal/replay` only reads it.
- `replay.Run`'s `Session` is a narrow seam on purpose: a test replays
  against a scripted double with no process at all, and the CLI path
  replays against a real `claude -p`, on the same contract.

## Tests

`internal/replay/replay_test.go`, on a one-commit local git fixture
repository:

- `TestRunMatchesARecordsDiff`: a scripted `Session` that edits a file
  the way the record's own `Diff` describes; `Run` answers `Matched:
  true` and `Diff` equal to the record's; a spy sees no push,
  hand_back or finish call.
- `TestRunDivergesFromARecordsDiff`: the same, but the scripted
  session's edit differs from the record; `Run` answers `Matched:
  false` and the replay's own diff, not the record's; the spy still
  sees nothing.
- `TestRunNeverLeaksTheNodesOwnEnvironment`: a secret planted in the
  test process's own environment (`t.Setenv`, not in the record's
  `Env`) never appears in the `Report` or in anything `Run` writes to
  stdout or stderr, because the session's `Spec.Env` carries only the
  record's own entries.

---
summary: How mesh-cli implements mesh-specs ADR 007 — the node image carrying Postgres and headless Chromium beside Go, Node and Python (scripts/image-tools-check.sh run in it by TestImageToolsE2E), internal/sandbox's Runtime (Podman, a test Fake) runs claude in a per-session pod with two mounts, an allow-listed env passed to podman by name, node.yaml's flat sandbox keys (mode, cpus, memory, pids, services_cpus, services_memory, registries, image), a mode left out following `podman --version` while an explicit on fails closed at start, a limit kill (OOM, pids, the runtime's timeout backstop) released as the node's condition with the heartbeat's reason, service sidecars started and health-checked in the session's pod before the agent (a required one failing releases the claim, an optional one is a note), the node image (images/node/Containerfile, embedded) pulled for the new version before a self-update swaps or `mesh node update` drains — a failed pull an updateError with no drain and no swap, the pull on a registry credential the platform brokers (`nodeRegistryToken`) written to a temporary auth.json passed by --authfile and removed after, `sandbox.image: build` building it locally — the pod mapping the host user onto the image's declared user (`--userns keep-id:uid=<image uid>,gid=<image gid>`, 1000 when it declares none; podman 4.3 or later), a session's HOME, pod, containers and volumes removed on every way it ends — `Session.Close` sure of the HOME (RemoveAll, then u+w, then `podman unshare rm -rf`) and logging what it could not remove — and a node start sweeping (`sandbox.Sweep`) the mesh-home dirs no running container mounts, the mesh pods with no running container and the exited mesh containers an earlier process left, a sandboxed Outlive session's pod its unit — the agent run detached (`podman run -d`, streams on `<workdir>.session/` files), `state.json` naming the pod, container and HOME, the pod and HOME left standing when the node lets go, kept by the start-up sweep, and reattached by the adopting node, so a sandboxed node's self-update no longer drains — and, amended 2026-10-17, a Codex session (an evaluation, its preflight, the second opinion) in its own pod from the image's codex with the same two mounts, CODEX_HOME at `$HOME/.codex` inside the session HOME, the allow-listed env by name, the preflight run in that pod, and the evaluator built from the image on a sandboxed node, logged once at start — and, amended 2026-12-01, harn pinned by version and sha256 checksum in the node image alongside claude and codex, a node with no pin configured refusing a harn lease at claim; channel mode still not sandboxed; and, amended 2026-12-04, a darwin Runtime for a Mac mini with no Podman — a lease's own short-lived macOS user, made and deleted with dscl and confined by a sandbox-exec profile written fresh per run — weaker than the Linux rootless-pod lane's network and resource isolation, on purpose, for now.
status: accepted
---

# ADR-007: The sandbox on the node

## Context

mesh-specs ADR 007 decides that every session runs in its own rootless
Podman pod, with its workspace and a temporary HOME the only mounts, an
allow-listed environment, limits from node.yaml, and a network that
refuses the LAN and the host. This records the choices mesh-cli made
implementing it that the spec leaves open or that differ in detail.

## Decision

- **One package, one interface.** `internal/sandbox` has `Runtime`
  (`Version`, `CreatePod`, `RunAgent`, `AddSidecar`, `ExecSidecar`,
  `ProbeTCP`, `Remove`), a
  `Podman` that shells out to `podman` one call per step, and a `Fake`
  that records the specs for tests. `Sandbox.Open` makes the session's
  HOME, `Session.Run` creates the pod, runs the agent and removes the
  pod, `Session.Close` removes anything left and the HOME.
- **Where it plugs in.** `harness.ClaudeCode.Sandbox`: nil is the old
  exec path, untouched; set, the harness writes the MCP config to
  `$HOME/mcp.json` (the mesh-context bearer on no command line), and runs
  `claude` with the same arguments otherwise in the pod. Every one-shot
  session (poll-mode build, evaluate, plan, research, rebase) goes
  through it. Channel-mode sessions are a later item; Codex sessions
  run in the pod too since the amendment of 2026-10-17 below.
- **Env by name.** The container's variables are given to `podman run`
  as `--env NAME` with the values in podman's own process environment,
  and `--unsetenv-all` drops the image's and podman's defaults, so no
  secret is on a command line and nothing else reaches the agent.
  Podman's process keeps only what it needs to find its storage —
  the node's `podmanPassthrough` values, `PATH`, `HOME`, `USER`,
  `LOGNAME`, `XDG_*`, `CONTAINERS_*` and `TMPDIR` — and keeps the
  node's whatever the container sets: rootless podman finds its store
  by `HOME` and `XDG_*`, and a session's temporary `HOME` there sent
  podman to an empty store and a pull it could not make (the dl360,
  2026-10-10; goal podman-keeps-the-nodes-home). A container variable
  with a passthrough name reaches the container as `--env NAME=value`
  instead (`envArgs`; its value is a path, never a secret), and every
  other variable stays a bare `--env NAME` read from podman's
  environment (`podmanEnv`).
- **node.yaml keys are flat**: `sandbox.{mode, cpus, memory, pids,
  services_cpus, services_memory, services_pids, registries, image, service_timeout}` rather than the
  spec's nested `limits {…}` / `services_budget {…}`; `sandbox: off`
  alone is the mode.
- **The mode.** `off` never asks the runtime. Left out, it follows the
  runtime: on when `podman --version` answers, off with one log line
  when not — a node upgraded onto a machine without podman keeps
  running as before. An explicit `on` without a runtime makes `mesh
  node start` refuse to start (fail closed; the service manager retries
  it), rather than heartbeating `harness_unavailable` every tick; that
  per-tick re-check is later, with the image pull.
- **Network enforcement** is pasta with `--no-map-gw` and
  `--no-hosts`, DNS through `169.254.1.1` (pasta's `--dns-forward`),
  and an nftables `inet` table loaded by a `--cap-add NET_ADMIN` init
  container from the node image (`nft -f -`): accept `lo`, established
  replies and DNS to the forwarder; drop the LAN, loopback, link-local,
  CGNAT, IPv6 loopback/ULA/link-local and the host's public addresses;
  accept TCP 443 and 80; drop the rest. A pod whose rules do not load
  is removed and the session errors.
- **Limit kills.** `--memory` with the same `--memory-swap`, `--cpus`,
  `--pids-limit`; the runtime's `--timeout` is the session timeout plus
  30 s, a backstop behind the node's own context (whose timeout is
  handled as before). An exit of 137 that podman reports `OOMKilled`,
  or that the node did not cause, is `memory`; 137 at or past the
  timeout is `timeout`; a failing exit whose stderr says fork could not
  get a process is `pids`. Each is a `*sandbox.LimitError`: the runner
  releases the item with the reason, records a decline so the node does
  not retake it for `DeclineHold`, and `Loop.NoteCondition` sends the
  reason as the heartbeat's `reason` for an hour while the node stays
  online.
- **The node image** (`images/node/Containerfile`, embedded in the
  binary as `nodeimage.Containerfile`; `internal/sandbox/image.go`).
  Debian with git, Go at go.mod's version (a test holds them together),
  Node LTS with npm and corepack, Python 3 with pip and uv, make and a C
  toolchain, gh, nftables, ca-certificates, a Postgres server
  (`postgresql-17`, `initdb`/`pg_ctl`/`psql` in `/usr/local/bin`, no cluster made)
  and headless Chromium (Debian's `chromium`) — amended 2026-10-13,
  below — and the claude, codex and harn CLIs, each at a version
  pinned in the file; a non-root user `mesh`;
  no secret. Neither claude nor codex updates itself: the CLIs are
  root-owned under `/usr/local`, `DISABLE_AUTOUPDATER=1` is in the
  image's ENV and — since `--unsetenv-all` drops that — in the
  sandbox's own `BaseEnv`, and `/etc/codex/config.toml` turns codex's
  update check off. harn carries no such guard of its own — its
  release is a bare tarball, not an npm package the registry's own
  integrity check already covers — so the image checks its downloaded
  binary's sha256 against `HARN_SHA256_AMD64`/`HARN_SHA256_ARM64` by
  hand and fails the build on a mismatch, naming both the pinned and
  the downloaded hash (amended 2026-12-01, below); the node runtime
  carries the same pin as `Runtime.HarnPin` and refuses a harn lease at
  claim when it is unset. `release-tag.yml` pushes it per tag (mesh-cli
  ADR-002 amendment).
- **Pull before the drain.** A self-update (`Loop.Image`) and `mesh
  node update` (`nodeUpdate.Image`) call `SandboxConfig.EnsureImage`
  for the *new* version once its release is verified and before they
  drain: `sandbox.EnsureImage(ctx, runner, ref, keep…)` pulls the ref
  and removes every other `ghcr.io/runsheet/mesh-node` tag but the
  new one and the running version's (its sessions still use it until
  they end; the next update removes it). Since 2026-10-13 a
  self-update swaps without a drain, sandboxed or not (below); the
  pull still comes first. The runner is
  injected (`sandbox.Runner`; `ExecRunner` in the node). A failed pull
  is returned: the self-update refuses the version with it as
  `updateError`, the command exits non-zero, nothing is drained or
  swapped, and the node stays on its old binary. Nothing falls back to
  a local build on its own. `sandbox: off` asks nothing; a mode left
  out on a machine whose `podman --version` fails is skipped the same
  way; an explicit `on` without podman is the error. The pull does not
  yet verify the cosign signature.
- **`sandbox.image`**: empty is `sandbox.DefaultImage(version)`,
  `ghcr.io/runsheet/mesh-node:<version>` (`:dev` for a dev
  build); `build` is that same ref built here by `sandbox.BuildImage`
  from the embedded Containerfile (`--build-arg MESH_VERSION=<version>`)
  in place of the pull, and the sessions run it; any other value is
  used as given, pulled the same way. `mesh node update <running
  version>` ensures the running version's image, which is how a node
  set to `build` makes its first one.
- **Heartbeat.** `HeartbeatExtras.Sandbox` → `sandbox {mode, runtime,
  image}` and `HeartbeatExtras.Reason` → `reason`, each only when set;
  the image is the reference, not yet its digest.
- **Services: the node opens the pod before the agent.** Build,
  evaluate and rebase sessions call `OpenSessionPod`: it opens the
  sandbox session itself, `Resolve`s the checkout and `Session.Start`s
  the pod with the services in it, so the node — not the harness —
  decides from the outcome whether the agent starts, and puts the
  result in the prompt. The session goes to the harness on
  `Job.Session`; `Run` runs the agent in the pod `Start` made, and the
  node's deferred `Close` removes the pod, its sidecars and the HOME on
  every way out (Run's own removal covers the agent's end). Plan and
  research sessions start no services.
- **Sidecars.** `podman run -d --pod … --pull missing` (the node user's
  store is the image cache; pruning is later), nothing mounted, env by
  name, `--name <pod>-<service>`. The services budget
  (`services_cpus`, `services_memory`) is split evenly between the
  sidecars; its process cap (`services_pids`, default 8192) is each
  sidecar's as-is, not divided — a services.yml service's own `pids:`
  replaces it for that sidecar alone, asking for more or fewer. Known
  databases' data stays in the container's own layer (no tmpfs yet); it
  goes with the pod. A sidecar listens on its declared *container*
  port: nothing is published on the host.
- **Health checks.** The declared `--health-cmd` runs in the sidecar
  (`podman exec <c> sh -c …`, a leading `CMD-SHELL` dropped); with none,
  a TCP connect to the first port from a short-lived node-image
  container in the pod (bash's `/dev/tcp`); with no port, a started
  service is ready. The spec's per-database default commands are not
  implemented: the TCP connect stands in for them. Each check runs
  every `--health-interval` (default 1 s, not Docker's 30 s), times out
  at `--health-timeout` (5 s), fails after `--health-retries` failures
  past `--health-start-period`, and all are awaited together within
  node.yaml's `sandbox.service_timeout` (default 120 s).
- **Outcomes.** All ready: the agent starts. The prompts (build,
  evaluate, rebase) get a `# Services` section before their rules, and
  `$HOME/.mesh-services` lists each service tab-separated — name,
  image, `127.0.0.1:<port>`s, `ready` or `failed: <why>`. An optional
  service that fails or is refused is a progress note naming it and
  why, and the agent is told it is missing. An item in `evaluating`
  takes no progress (the platform refuses it), so an evaluation puts
  that note in its verdict's notes. A required one that fails or is
  refused starts no agent: a build is released (`ReleaseWorkItem`,
  `services: required service <name> (<image>) did not come up:
  <why>`) and held off in `Declines`; an evaluation is left unevaluated
  and held off the same way; a rebase is failed with that reason. A
  required service refused for its registry makes no pod at all, so
  nothing is pulled. A `.mesh/services.yml` that cannot be read is a
  required service that failed.
- **Git identity.** The session's `.gitconfig` carries the session's
  agent identity, never the operator's (amended 2026-10-03, below).

### Amendment 2026-09-28: a build's validation runs in the session's pod

A build's declared validation ([ADR-014](adr-014-a-build-validates-before-it-pushes.md))
runs each step as one `Session.Run` of the build's own session — a
fresh pod of it, since the agent's went with the agent — with the
workspace mounted and the same allow-listed env; the attestation names
the node image by digest (`sandbox.ImageDigest`) and says `sandboxed:
true`. A limit kill there is the step's failure, not the node's
condition. With `sandbox: off` the steps run on the host and the
attestation says `host:<hostname>`.

## Consequences

- A sandboxed node needs accounts: the operator's own `~/.claude` login
  is not mounted, so a session with no account the platform or
  node.yaml gives it cannot authenticate.
- The node image must carry `nft` and put its toolchains on the fixed
  `PATH` the sandbox sets.
- The pids heuristic reads stderr; a session that swallows fork errors
  fails as an ordinary exit.

## Amendment — 2026-10-02 (goal builtin-is-mesh-context)

The built-in attachment is `mesh-context` (`tools.Builtin`, mesh-cli
#264/#396); `prologue` is the deprecated alias read until 2026-10-28.
"Where it plugs in" said the harness writes the MCP config to
`$HOME/mcp.json` "the Prologue bearer on no command line" — the
built-in's old name, left unfixed in this decision after the rename
reached the node's own attachment (`adr-006`'s 2026-09-28 amendment).
It now says the mesh-context bearer; nothing about where the config is
written or how it is read changes.

## Amendment — 2026-10-03 (goal every-actor-has-a-name, item 2)

"Git identity" said the session's `.gitconfig` carries the operator's
`user.name`/`user.email`, read from the host's global git config at
start. It no longer does: no session commits as the node's owner. The
`.gitconfig` names the session's agent, `Mesh <role> (<slug>)
<mesh-<role>+<slug>@runsheet.dev>`, passed to `Sandbox.Open` per session
(`sandbox.GitIdentity`); `sandbox.Config.GitName`/`GitEmail` and
`nodecmd.go`'s `gitIdentity` are gone. The checkout's hooks directory
(`<workdir>.hooks`, its `prepare-commit-msg` adding the paired person's
`Co-Authored-By`) is mounted read-only beside the workspace, and the
`GIT_AUTHOR_*`/`GIT_COMMITTER_*` variables are allowed into the pod.
An evaluation's pod gets no identity. [ADR-024](adr-024-a-session-commits-as-its-agent.md)
is the decision.

## Amendment — 2026-10-10 (goal the-agent-container-owns-its-home)

The pod maps the host user onto the image's user:
`--userns keep-id:uid=<image uid>,gid=<image gid>`, where it used to
pass a bare `--userns keep-id`. `Podman.CreatePod` reads the image's
declared user with `sandbox.ImageUser` (`podman image inspect --format
{{.Config.User}} <image>`) on the Podman's own run path, fills
`PodSpec.UID`/`GID`, and `PodCreateArgs` formats the flag with
`KeepIDUserns`. An image that declares no user, or one by name only,
falls back to `DefaultImageUID`, 1000 — the node image declares `USER
1000:1000` (images/node/Containerfile) — and an inspect that fails
uses 1000 too and makes the pod anyway: a missing image is the agent
run's error to report, not the mapping's.

Why: on the dl360 (2026-10-10) the nodes run as Linux users uid 1002
and 1003. A bare `keep-id` maps the host user onto the same uid inside
— 1002 — while the agent runs as the image's 1000, and the session
HOME the node makes 0700 with 0600 files was unreadable: every
sandboxed session died at its first read, `Invalid MCP configuration:
EACCES: permission denied, open '/tmp/mesh-home-…/mcp.json'`. It only
ever worked for a uid-1000 operator. Mapped onto the image's user, the
HOME, the workspace and the context files the node writes as the host
user are the agent's own inside.

keep-id's `uid=` and `gid=` options need **podman 4.3 or later**; that
is the sandbox's floor. An older podman refuses the flag at `pod
create`, and the session errors as a pod that cannot be made does.

## Amendment — 2026-10-10 (goal a-sessions-temporary-home-is-removed-when-its-pod-ends)

On the dl360 (2026-10-10) sandboxed sessions left 370 `/tmp/mesh-home-*`
directories, 150 GB, in a day — 14 in use — and exited containers and
pods with nothing running. "One package, one interface" said
`Session.Close` removes anything left and the HOME; it tried, with a bare
`os.RemoveAll` whose error was dropped, and what the agent writes into
its HOME — Go's 0555/0444 module cache, files keep-id's mapped subuids
own — made it fail. A node killed or restarted left the rest: a
sandboxed session wrote no session state then, so no later process
could find it to adopt (since 2026-10-13 it does: the pod is the
session's unit, below).

- **Close is sure, and says when it is not.** `Session.Close` removes
  every pod the session made with `Runtime.Remove` — `Podman.Remove` runs
  `RemoveArgs`: `podman rm --force --volumes --time 5 --filter
  pod=<pod> --filter name=^<pod>-` (the agent's and the sidecars' own
  containers with their anonymous volumes), then `podman pod rm --force
  --time 5 <pod>` — and the HOME with `removeHome`: `os.RemoveAll`;
  failing that the tree made owner-writable and `RemoveAll` again;
  failing that the runtime's new `RemoveTree`, `podman unshare rm -rf
  <path>`, inside the node user's user namespace where the subuid-owned
  files are its own, then the path checked gone. Close returns every
  failure joined, and the node never drops it: `SessionPod.Close`, the
  harness's own session (`Session.CloseAndLog`) and a validation's own
  session log `sandbox: session <label>: close: <err>` (`CloseLine`)
  through the node's logger (`OpenSandbox` sets `Sandbox.Logf`).
- **Every way a session ends tears it down**, each proved by a test with
  the `Fake` and a sandbox whose `TempDir` is the test's
  (`internal/node/sandbox_teardown_test.go`: no `mesh-home-*` left, every
  pod made removed): a build that finishes, an evaluation that finishes,
  a hand-back (a required service down, released before any agent), a
  limit kill, a drain (the node's context cancelled while the agent
  runs), the harness's own session, and a validation that opens its own.
- **A node start sweeps what an earlier process left.**
  `sandbox.Sweep(ctx, rt, tempDir) (SweepResult, error)`
  (`internal/sandbox/sweep.go`) reads the store with the Runtime's new
  `ListContainers` (`podman ps --all --format json`, a running one's
  host mounts from `podman container inspect`) and `ListPods` (`podman
  pod ps --format json`) and removes, in order: every exited container of
  a session — labelled `mesh.session`, named `mesh-…`, or in a mesh pod —
  by `RemoveContainer` (`podman rm --force --volumes`), so its anonymous
  volumes go; every mesh pod (labelled `mesh.session` or named `mesh-…`)
  with no running container but its infra, by `Remove`; and every
  `mesh-home-*` directory directly under the sandbox's `TempDir`, owned
  by the node's user, that no running container mounts (the directory
  or a path inside it), by `removeHome`. A HOME a running container
  mounts — a session still running — is counted in use and never
  touched; another node user's HOME in a shared `/tmp` is that node's
  to sweep against its own store; a listing that fails sweeps nothing,
  since without it a HOME in use cannot be told from a stale one.
  `node.SweepSandbox` runs it in `mesh node start`, poll and channel
  mode alike, after the sessions of the process before are adopted and
  before the first tick, and logs `sandbox: swept N homes, M pods, K
  containers at start (L homes in use)` (`SweepResult.Line`), a failed
  removal as `sandbox: sweep at start: <err>`. `sandbox: off` sweeps
  nothing.

The hourly cron the dl360 ran in the meantime (`/etc/cron.hourly/mesh-home-sweep`)
has the same shape and goes once a node there runs the quartermaster:
[ADR-034](adr-034-the-quartermaster-keeps-the-node-fit.md)'s scratch
check runs this sweep every ten minutes, not only at start, beside the
`/tmp` reaping that replaces `/etc/cron.d/mesh-tmp-clean`.

## Amendment 2026-10-13: the image carries Postgres and headless Chromium

Goal `a-node-validates-every-enrolled-repo-with-the-tools-it-needs`,
item 1. latchkey's `conformance` step (`scripts/time-conformance.sh`)
needs headless Chrome and a Postgres server; the image had neither, so
it exited 1 on untouched main and every item failed on its environment.

- **In the image.** `postgresql-${PG_MAJOR}` and
  `postgresql-client-${PG_MAJOR}` (`PG_MAJOR=17`, trixie's) with
  `/usr/lib/postgresql/${PG_MAJOR}/bin`'s binaries linked into
  `/usr/local/bin` — on the session's PATH, which is
  `sandbox.DefaultPath` and not the image's ENV (`--unsetenv-all`),
  ahead of `/usr/bin`'s pg_wrapper — so `initdb`, `pg_ctl`, `postgres`
  and `psql` answer to the session's non-root user; `create_main_cluster = false` before the install, so
  the image holds no cluster and no running server — a check runs
  `initdb` into a temp dir of its own and starts it on a unix socket
  there. And `chromium` (with `fonts-liberation`), `/usr/bin/chromium`.
- **Why Debian's Chromium, not Chrome for Testing.** The image is
  built for linux/amd64 and linux/arm64 (`PushImage`); Debian trixie
  builds `chromium` for both, from the same security-updated source,
  while Chrome for Testing ships no linux arm64 build. A check that
  looks for `google-chrome` or `chrome` finds neither; one that takes
  `CHROME_PATH`/`PUPPETEER_EXECUTABLE_PATH` is given
  `/usr/bin/chromium` by the repo. In a pod Chromium runs with
  `--no-sandbox`: the pod is the sandbox, and a rootless pod has no
  user namespace left for Chromium's own.
- **In the image, not in a repo's `validate.yml`.** A browser and a
  database server are a machine's packages (apt, root, a few hundred
  MB), which a session's non-root user cannot install and a
  `validate.yml` step would download on every run. What a repo can
  install as its user — its npm packages, a Go module — stays the
  repo's, in its lockfile.
- **Proven in the image.** `scripts/image-tools-check.sh` prints one
  PASS/FAIL line for node/npm with `npm ci && npx tsc --version` in
  `images/node/testdata/tools-fixture`, for a Postgres server started
  and `select 1`, and for Chromium's `--headless --version` and a
  headless `--dump-dom`; `TestImageToolsE2E` (`-tags e2e`,
  `internal/sandbox/tools_e2e_test.go`) builds the embedded
  Containerfile, or takes `MESH_TOOLS_IMAGE`, and runs it there
  (docs/e2e-sandbox.md, Tools check). The image's own build checks
  `initdb`/`pg_ctl`/`psql --version` and `chromium` by its package, as
  it does nftables: the arm64 build runs under qemu-user.

## Amendment 2026-10-13: the image is pulled on a registry credential from the broker

`ghcr.io/runsheet/mesh-node` refuses anonymous pulls (mesh-cli ADR-002's
amendment, "The package is private while the repository is"), and the
node pulled it with a bare `podman pull <ref>`: on goal budget-pause the
pull of `ghcr.io/runsheet/mesh-node:dev` was `unauthorized`, so a
sandboxed node could not ensure its image unless its operator had run
`podman login ghcr.io` by hand. The pull is now authenticated the way
`PushImage`'s push already is:

- **The credential comes from the broker, the platform.**
  `sandbox.EnsureImage(ctx, run, ref, broker, keep...)` asks its
  `RegistryBroker` for `RegistryHost(ref)` — the ref's first component
  when it names a host, else `docker.io`. On the node the broker is
  `node.RegistryBrokerOf(gateway.Client)`, which reads
  `nodeRegistryToken(registry: String!): Map` →
  `{registry, username, token, expiresAt}`
  (`gateway.Client.NodeRegistryToken`): for `ghcr.io`, a GitHub App
  installation token with `packages: read` on the node image's package,
  issued to the node the bearer names. No item is held when an update
  ensures its image, so the item's `issueItemRepoToken` (contents on one
  repo) is not the source; nor is any token the node already has —
  neither the gateway's schema nor `specs/contracts` carried a registry
  credential before this. `SandboxConfig.EnsureImage` takes the broker;
  `ensureNodeImage` (`mesh node update`, `mesh node upgrade`, the
  self-update's `Loop.Image`) passes `RegistryBrokerOf` on
  `platformClient()`.
- **On an auth file of its own.** The credential is written as a
  containers `auth.json` logging in to that registry (`registryAuthAs`;
  user `x-access-token` when the broker names none) in a fresh temporary
  directory, passed by `podman pull --authfile <file> <ref>`, and the
  directory removed once the pull returns, whether it pulled or failed.
  It is never in the image, a build context, the operator's
  `~/.config/containers/auth.json` or a session's HOME.
- **An image that needs no credential still pulls.** A broker with none
  for the registry (a null answer), a platform without
  `nodeRegistryToken` (`IsUnsupported`), a nil broker (no
  `~/.mesh/token` to ask on) — each pulls with no `--authfile`, on
  podman's own login, as before. A broker that errs is not the pull's
  failure: the pull goes as podman's login has it, and if that fails its
  error ends `(registry credential: <the broker's error>)`.
- **A session's pod does not pull the node image on a credential.** The
  agent and validation containers run with `--pull missing`
  (`internal/sandbox/podman.go`), so they use the image the update
  ensured; a node whose image is missing at session start still pulls it
  anonymously there and fails as before. Service sidecars pull only
  public images (mesh-specs ADR 007, Services), anonymously.
- **The platform half.** `nodeRegistryToken` is a platform field this
  change reads before the platform serves it; until it does every pull
  goes as before, so the rollout is not a flag day. The fake gateway
  answers it from `RegistryTokens` (`gatewaytest`).
  `TestEnsureImagePullsOnTheBrokersCredential` (`internal/sandbox`) and
  `TestEnsureImagePullsOnTheGatewaysRegistryToken` (`internal/node`)
  prove the `--authfile`, its login and its removal after a pull that
  succeeds and one that fails.

## Amendment 2026-10-13: the pod is the session's unit (goal a-sandboxed-session-outlives-the-node)

A sandboxed session ran its agent attached — `podman run -i`, the node
holding its stdin and stdout — and wrote no session state, so it ended
with its node and no later process could adopt it; a sandboxed node's
self-update drained first, waiting out its longest build. mesh-specs
ADR 008 makes a session's unit, not the node, its owner; for a
sandboxed session that unit is now its pod (mesh-cli ADR-009's
amendment of the same date, Sandboxed sessions):

- **The agent runs detached.** A sandboxed `Job.Outlive` session
  (`ClaudeCode.DetachSandboxed`, set by `mesh node start` with a
  sandbox) starts its agent with `Session.StartDetached` →
  `Runtime.StartAgent` — `podman run -d` (`StartAgentArgs`) in the
  session's pod, beside its sidecars, under the same limits, mounts,
  env and `--userns keep-id` as an attached run (the dl360's podman shim
  rewrites that flag and is unaffected) — its stdin, stdout and stderr
  redirected inside the container to `<workdir>.session/.prompt`,
  `output.jsonl` and `stderr.log`, each file's directory mounted at its
  own path. The container is named `sandbox.AgentName(pod)`
  (`<pod>-agent`); `AgentState` (`podman container inspect`),
  `StopAgent` (`podman stop --time 10`) and `WaitAgent` find, read and
  stop it by that name from any process.
- **`state.json`.** The session writes the host session's state file
  with `runner: podman` (`sessionunit.SandboxRunner`), `pid` 0, `unit`
  and `container` the agent's container, and `pod` and `home`: what a
  node after this one needs, and never a secret. The prompt file is
  removed after the agent's first event.
- **Letting go.** The node's cancel `Detach`es the session: `Close`
  after it removes nothing, so the pod, its sidecars and the HOME stand
  while the agent works. Only the session's own timeout stops it
  (`--timeout` on the container, and the attacher at `startedAt +
  timeout`).
- **Adoption and the sweep.** `FindSessionsIn(root, ids, sb)` finds it
  and judges it by its container; `Runner.AdoptItem` reattaches the pod
  and HOME (`Sandbox.Reattach`, or `ReattachHome` when the pod is gone)
  so validation runs in them, then removes both after the finish. A
  session that is no longer the node's is stopped and its pod, HOME and
  session directory removed (`harness.RemoveSandboxedSession`). The
  start-up sweep above runs after adoption and keeps every found
  session's pod, containers and HOME, running or exited
  (`sandbox.SweepKeeping`); the HOME rule — a `mesh-home-*` no running
  container mounts is swept — still holds for everything else.
- **The self-update does not drain.** With the pod outliving the node,
  `Loop.update` swaps at once on a sandboxed node too (ADR-009's
  amendment), logging the no-drain line with ` (sandbox: on)`.
  `TestSandboxedSelfUpdateMidSessionFinishesOnTheNewNode` proves an
  upgrade mid-session on `sandbox.Fake`: the agent runs on, the new
  loop adopts and finishes it, the item's heartbeats never stall.
- An attached run (`Session.Run`) remains for every session that is not
  `Outlive` — validation steps, channel mode — and those still end with
  the node.

## Amendment 2026-10-15: a broken runtime is typed, and the sandbox can probe for it

Goal `a-runtime-that-cannot-start-a-session-stops-claiming`, item 1. A
root `podman` run on grapevine (2026-10-15/16, memory
`root-podman-poisons-rootless-storage-2026-10-16`) poisoned the node
user's rootless storage, and every session's pod failed the same way
every other failure does: reported as a code failure, retried and
re-planned. `*sandbox.RuntimeError` (`Op`, podman's own words, `Unwrap`,
and `EnvironmentKind()` always `validate.RuntimeBroken`,
[ADR-030](adr-030-an-environment-failure-names-its-kind.md)'s amendment)
names the container runtime itself failing to do what a pod needs,
never the agent's own command failing inside one that started fine:
`Podman.CreatePod` — the pod and the network-rules init container
("Where it plugs in" and "Network enforcement" above) — `RunAgent`'s
container create and `StartAgent` wrap a failure there in it when
podman's own output is its words for a broken runtime
(`validate.IsRuntimeBroken`), and `RunAgent` wraps a podman that did
not run at all (no `*exec.ExitError`) the same way rather than
returning it bare.

`(*Sandbox).Probe(ctx) error` is the cheapest check that the runtime
can start a pod for a session to run in: `Runtime.Version`, then a
throwaway pod — labelled `mesh.probe` (`ProbeLabel`), the node image's,
no network rules of its own session's — created and removed at once. A
healthy runtime answers nil; one that cannot — the same storage,
namespace or absent-runtime failures — answers the same
`*RuntimeError`. `Fake` gains `CreatePodErr` (honoured by `Probe`
alongside the existing `VersionErr`, and passed through unwrapped when
it is already a `*RuntimeError`), so `internal/node` can break and heal
a runtime in a test without a real podman. Probing before a claim,
holding on it and reporting it on the heartbeat are later items of the
same goal; this amendment is the typed failure and the probe alone.

### Tests

`internal/sandbox/podman_test.go` and `internal/sandbox/sandbox_test.go`
prove the wrapping (a storage or namespace refusal on `CreatePod`,
`RunAgent` and `StartAgent` is a `*RuntimeError`; an ordinary nft
failure or agent exit is not) and `Probe` on the `Fake`, healthy and
broken (`TestProbeOnAHealthyRuntime`, `TestProbeOnABrokenRuntime`), and
that a `*RuntimeError`'s reason for the platform opens `runtime_broken: `
(`TestRuntimeErrorReasonOpensWithItsKind`).

## Amendment 2026-10-16: a postgres service gets a writable PGDATA

Goal `the-sandbox-gives-postgres-a-data-directory-it-can-write`. Under
keep-id (the 2026-10-10 amendment above) the image's
`/var/lib/postgresql/data` belongs to the pod's user, not the uid
postgres's entrypoint runs as inside, and the entrypoint's `chmod` of it
fails: `initdb: could not change permissions of directory
"/var/lib/postgresql/data": Operation not permitted`. Every evaluation
of foghorn, purser and loom's "pull requests are judged by the node"
items ended not evaluated this way on 2026-10-16.

`internal/sandbox/services.go`'s `finish` now gives every resolved
`postgres` or `postgis` service, from either source —
`.mesh/services.yml` or a workflow's `services:` — `PGDATA=/tmp/pgdata`
and `POSTGRES_INITDB_ARGS=--no-sync` (`postgresDefaults`,
`PostgresDefaultPGDATA`, `PostgresDefaultInitdbArgs`) unless the
repository already set that variable itself, in which case its own
value is kept. `/tmp` is writable by the pod's user under keep-id, and
`--no-sync` keeps the default's `initdb` as cheap as the tuning already
turns the running server's durability off.

## Amendment 2026-10-17: Codex sessions run in the pod (goal codex-sessions-run-in-the-sandbox)

The node image has carried `codex` (0.157.0, `images/node/Containerfile`)
since the sandbox began, yet only Claude sessions ran in a pod: the Codex
evaluator was built only when `codex` was on the node user's host
`PATH` (`codexSecondOpinion`) and ran `codex exec --json` on the host
with the node user's whole network and filesystem view. On the dl360s,
with no host codex installed, 17,471 evaluations ran with none on Codex
although the platform issued a ChatGPT Pro credential to both nodes
(2026-10-10 to 2026-10-15). A Codex session is now a sandboxed session
like any other:

- **Where it plugs in.** `harness.Codex.Sandbox`: nil is the host path,
  unchanged; set (or a job carrying its `Session`), `Codex.Run` goes
  through `runSandboxed` (`internal/harness/codexsandbox.go`): `codex
  exec --json --sandbox workspace-write -c
  sandbox_workspace_write.network_access=true …` from the node image
  (`Codex.SandboxBinary`, default `codex` on the image's `PATH`), the
  prompt on stdin, the stream read by the same parser. An evaluation, a
  pinned evaluation and the urgent/high second opinion all take it.
- **The two mounts.** The item's workspace (with, for a worktree, the
  shared clone's git dir as for Claude) and the session's temporary
  HOME — nothing else. The session's **`CODEX_HOME` is
  `Session.CodexHome()`, `$HOME/.codex`, inside that HOME**
  (`prepareSandboxHome`): its `config.toml` of MCP servers (the
  built-in `runsheet` as `RelayScript` in the HOME on a token file in
  the `CODEX_HOME`, the pod having no `mesh` binary; console tools by
  variable name) and the issued credential's `auth.json` the node
  places (copied in at 0600, written back to `CodexLoginCache` when
  Codex refreshed it). A host `CODEX_HOME` path never reaches the pod:
  `Session.Env` moves the name under the HOME.
- **Env names.** The pod's environment is `Session.Env` from the
  allow-list, every variable given to podman as a bare `--env NAME`
  with its value in podman's process environment (goal item 6; HOME,
  PATH and the limit variables included, so the passthrough exception
  above reaches no container variable): `CODEX_HOME`, `OPENAI_API_KEY`
  or `CODEX_API_KEY` (an API-key credential; a ChatGPT login is the
  `auth.json` alone), `MESH_ACCOUNT`, `MESH_ITEM`, `MESH_SESSION_KIND`,
  `MESH_TOOL_*`, the agent identity and `BaseEnv` — `GH_TOKEN` and
  `GH_CONFIG_DIR` no longer among them (amendment 2026-10-19, below).
  No token, key or `auth.json` content is on a command line
  or in node.log: the stream and stderr are redacted by a streaming
  redactor that holds a secret's prefix across write boundaries
  (`streamredact.go`, `TestStreamRedactorSplitSecret`).
- **The same pod.** The same nftables rules, `--cpus/--memory/--pids-limit`
  and `LimitEnv`, service sidecars (`OpenSessionPod` before the family
  is chosen, the pod handed to whichever harness runs), and the same
  limit classification: an OOM, pids or timeout kill is the
  `*sandbox.LimitError` the node releases and reports as its condition.
- **The preflight runs in the pod** (ADR-011's preflight;
  `internal/harness/codexpreflight_pod.go`, `preflightSandboxed`): in
  the evaluation's own pod and with the CODEX_HOME and env the session
  will get, each step a `Session.Exec` container (`ExecName`) before
  the session's `codex exec`: (1) the image's `codex mcp get runsheet`,
  (2) the tools/list handshake over the relay's stdio in the pod, on
  the token file the session's relay reads, and (3) `codex sandbox -c
  sandbox_mode="workspace-write" -c
  sandbox_workspace_write.network_access=true -- <PodProbeLoopback>`,
  `node` binding 127.0.0.1:0 since the pod has no `mesh sandbox-probe`.
  It proves what the session will see, not what the host has. A failure
  moves an unpinned evaluation to Claude (`Codex preflight failed
  (<why>); evaluating on Claude`), keeps a pinned one waiting, and
  makes a second opinion `unavailable: preflight …`, as ADR-011 says.
- **Image or host, said at start.** `mesh node start` builds the Codex
  evaluator from the node image on a sandboxed node whether or not the
  host has codex — `Sandbox.CodexVersion` (`podman run --rm --network
  none <image> codex --version`, `Runtime.ImageExec`) — and never uses
  host codex there; with the sandbox off, from the host binary as
  before; neither, none, and the node evaluates on Claude. It logs
  which once per start (`codexSourceOf`): `codex: evaluations on Codex
  from the node image (codex 0.157.0) when an issued Codex credential
  has headroom, else on Claude; …`, `… from the host binary <path> …`,
  or `codex: no Codex evaluations: <why>` (neither has it, the image
  lacks it on a sandboxed node, or the sandbox is off and the host has
  none). A sandboxed node with no Codex account issued still evaluates
  on Claude.
- **Unit and adoption.** A Codex evaluation on a sandboxed node is
  `Outlive` and runs detached in its pod (`Codex.DetachSandboxed`,
  `runDetached`), with `state.json` naming `harness: codex`, the pod,
  container and HOME, the token file and the login's `loginFile`/
  `loginCache` paths; the next process adopts it (`Codex.Attach`,
  `AdoptEvaluation` by the state's adapter) as the 2026-10-13
  amendment adopts a Claude one (ADR-009, ADR-005's and ADR-011's
  amendments of this date). The second opinion and a host Codex
  session are not `Outlive` and end with the node.

### Tests

`internal/harness/codex_sandbox_test.go` (`TestCodexRunsInTheSandbox`:
the argv, two mounts, CODEX_HOME inside HOME, bare `--env` names, a
secret split across stderr writes absent from argv and log, a
`LimitError`), `internal/harness/codexpreflight_test.go` and
`internal/node/codexpod_eval_test.go` (the preflight's three steps in
the session's pod before it; a failure evaluating on Claude),
`internal/commands`' `TestCodex*` source tests, `internal/node`'s
`TestCodexPodSessionAdopted`, and the e2e `TestCodexEvaluationInAPodE2E`
run by `scripts/e2e-sandbox.sh` (docs/e2e-sandbox.md, *The Codex
case*), whose path runs over the fake runtime in every `go test` as
`TestCodexEvaluationInAPodOverTheFake`.

## Amendment 2026-10-17: the start-up sweep covers a host session's scratch

[ADR-036](adr-036-a-host-sessions-scratch-dies-with-the-session.md)
(goal a-host-sessions-scratch-dies-with-the-session). The sweep above,
`sandbox.Sweep`, still runs on a sandboxed node alone. Beside it, on
every node, sandboxed or not, `mesh node start` now runs the scratch
sweep (`node.SweepScratch`), right after `SweepSandbox` and with the
same found sessions. That sweep removes every dir under the scratch root
`<work root>/.scratch` and the node's own `mesh-session-`, `mesh-gh-`,
`mesh-claude-` and `mesh-node-*` dirs under `/tmp`. It keeps what a
found session names, a path held live, another user's dir and a symlink,
and it logs `scratch: swept <n> dirs, <bytes> bytes at start (<k> kept)`.
`mesh-home-*` stays this sweep's on a sandboxed node, because only it
knows which HOME a running container mounts. The scratch sweep takes
`mesh-home-*` on a host node, where no container mounts one. A pod's own
TMPDIR is unchanged: a sandboxed session gets no host scratch.

## Amendment 2026-10-19: no GitHub credential in the pod; the relay on the node

[ADR-038](adr-038-a-session-runs-as-ordered-steps.md) (goal
a-session-runs-as-ordered-steps-like-an-actions-job; runsheet adr-061
§4, one exchange). The pod — the session's job container — holds no
GitHub credential and no session bearer:

- **No `GH_TOKEN` in the pod.** `AllowedEnv` no longer lists `GH_TOKEN`
  or `GH_CONFIG_DIR`, and `HeldOutEnv` (`GH_TOKEN`, `GITHUB_TOKEN`,
  `GH_ENTERPRISE_TOKEN`, `GITHUB_ENTERPRISE_TOKEN`, `GH_CONFIG_DIR`) is
  refused by `Allowed` whatever the list says. The HOME's gh config dir
  is empty and gh there signed out; a sandboxed build no longer makes a
  gh config dir or `SessionEnv` at all. What this ADR's Decision said
  of the item's token reaching the pod (ADR-001) is withdrawn.
- **No token in the workspace.** A sandboxed build's checkout carries no
  credential helper: its `ItemCred` is env-only, the node's fetches and
  push run on `OnItemToken`, and the checkout step fails if any git
  config the pod mounts names the token (`session.Checkout`).
- **The relay on the node.** The pod's runsheet relay (`RelayScript`)
  no longer reads a token file in the HOME: the node serves one relay
  endpoint per pod session (`mcprelay.Serve`, an HTTP server on
  `runsheet.sock`, 0600, in the HOME) that forwards to the gateway's
  `/mcp` on the bearer read per request from a token file kept on the
  node; and every MCP server goes through the session proxy
  ([ADR-038, one proxy](adr-038-a-session-reaches-every-mcp-server-through-one-proxy.md)).
  The pod mounts sockets, never a token.

The node fetches, pushes or records the changeset, and finishes, from
outside the pod. `TestProbeSessionE2E` greps the pod's env and files for
`ghs_`, `TestSandboxedSessionsE2E`'s stub agent greps its container for
`ghs_` and `mesh-session`, and `TestJobContainerHoldsNoCredential` and
`TestBuildRunsAsSessionStepsE2E` prove it on `sandbox.Fake`.

## Amendment: a container is sized by its request, its limit and its priority

Goal `a-job-is-sized-by-request-and-limit`. `sandbox.Limits` (used by
both `AgentSpec.Limits` and `SidecarSpec.Limits`) carries `Memory` (the
request) and now a `Limit` (the hard cap) and a `Priority` beside it:

- **Memory stays two cgroup v2 numbers, but the hard one can be
  given rather than guessed.** `Memory` is still the soft limit alone:
  `--cgroup-conf memory.high=<bytes>`, where the kernel reclaims the
  container's pages and slows it rather than killing it. `Limit`, when
  set, is `memory.max` (`--memory`, `--memory-swap` the same) taken
  directly from the caller's own hard cap, not derived. With no
  `Limit`, `LimitArgs` falls back to the old guess, `MemoryGuardFactor`
  (2×) times the request — the behaviour before this amendment, kept
  for a caller that still names a request alone. A `Limit` podman takes
  but `parseSize` does not (sidecars.go) stays the old hard cap, used
  literally; so does an unparseable `Memory` with no `Limit`, as
  before.
- **Priority is cgroup v2's `cpu.weight`.** `LimitArgs` adds
  `--cgroup-conf cpu.weight=<n>` whenever `Priority` is set, from
  `PriorityWeight` (`internal/sandbox/podman.go`): cgroup v2's own
  default, 100, for `PriorityBuild` and for a priority `PriorityWeight`
  does not name, and twice that, 200, for `PriorityMergePath` — the
  catalogue's class 1, "merge path" (`internal/catalogue`'s `Kind.Class`
  comment) — so a merge-queue validation is not starved of CPU by
  ordinary build work contending for the same node. An empty
  `Priority` adds no flag at all, cgroup v2's own default applying as
  it always did.
- **Nothing wires a caller's job kind to a `Priority` yet.** This
  amendment is `internal/sandbox` alone: `LimitArgs`, `Limits.Limit`
  and `Limits.Priority` exist and are tested, but no `AgentSpec` this
  node builds sets `Limit` or `Priority` today; a later item of the
  same goal is where a lease's request, limit and priority (from the
  catalogue's `resources` and `class`) reach `sandbox.Limits`.

### Tests

`internal/sandbox/podman_test.go`'s
`TestLimitArgsSetsCgroupFromRequestLimitAndPriority`: a request of 6
GiB and a limit of 12 GiB set `memory.high=6442450944` and
`--memory`/`--memory-swap 12288m`; `PriorityMergePath`'s `cpu.weight`
outweighs `PriorityBuild`'s; a request with no limit still gets the old
2× guess (also 12288m at this ratio, so the test checks it as its own
case); and, since a 12 GiB limit on a 6 GiB request cannot alone tell
the limit path from the guard's coincidence at exactly 2×, a 9 GiB
limit on the same 6 GiB request proves the limit wins literally
(9216m, not the guard's 12288m).

## Amendment 2026-11-30: a dead service names itself in the lease log and the suite's result

Goal `a-service-container-has-room-for-a-browser`, item 2, following
item 1's own amendment giving each sidecar its process cap from
`sandbox.services_pids` or the service's own `pids:` (above, "a
container is sized by its request, its limit and its priority"'s
sibling for services' own pids cap). A required service's own process
cap, once set, is worth watching: a sidecar that hits it dies with
nothing to say so on its own.

- **`ServiceStatus.PidsCap`** carries the sidecar's own resolved cap —
  `services_pids` split across the pod's services, or the service's
  own `pids:` in place of it — from `Session.Start`, beside `Ready`
  and `Why`, for whatever reads a service's own status after it to
  compare its death against.
- **`Exit.PidsPeak`** is the container's cgroup v2 `pids.peak`, the
  most processes it held at once: set directly on the `Fake` runtime
  for tests, since the `Podman` runtime does not read it today and so
  always answers 0 there — an honest gap, not a guess at the rootless
  cgroupfs path, left for a later item once it can be verified against
  a running rootless Podman.
- **The node watches its required services, not only its agent.**
  `watchPod` (ADR-044) already polls the agent's own container and
  ends the lease when it dies; `watchServices`, its sibling, polls
  every required service's sidecar the same way, on the same
  `PodWatchEvery` ticker, for as long as the lease's pod stands — but
  a service dying is never the lease's own death the way the agent's
  is. A dead required service is named once in the node's log — its
  name, its exit code, and "process cap reached" when its `pids.peak`
  reached its own `PidsCap` — and the lease's run_suite run, if one is
  going, has every lane still open stopped with the same words
  (`RunSuite.StopAllLanes`, run_id-agnostic since the dying service
  has no one run_id to name, unlike a session's own `stop_suite`): a
  step a service's death stopped is answered `stopped: true,
  stop_reason: "service <name> exited <code>[: process cap reached]"`,
  its own exit still whatever killing it left. The lease itself runs
  on: its session is told nothing beyond what the stopped lane's
  answer already says, and a later run_suite call opens new lanes in
  the same pod same as ever — a required service does not come back
  once it is gone, so a lane that asks for one again finds it still
  dead.

### Tests

`internal/sandbox/sidecars_test.go`'s
`TestServiceStatusNamesItsOwnPidsCap`: a service with no `pids:` of its
own gets the pod's split `services_pids`, and one with `pids: 2048`
gets exactly that, both on `ServiceStatus.PidsCap`. `internal/nodev1/servicewatch_test.go`'s
`TestWatchServicesNamesADeadRequiredServiceAndStopsOpenLanes`: a lease
pod with one required service (`pids: 200`) and one open run_suite
lane, the service's sidecar ended on the `Fake` runtime at exit 1 with
`PidsPeak: 200` — the node's log names `service db exited 1: process
cap reached`, and the run's finished answer has the lane's step
`stopped: true` with the same words in its `stop_reason`, while the
lease itself is left running (not cancelled).

## Amendment 2026-12-01: the node image pins harn by version and checksum

Goal `a-node-runs-a-harn-goal-job`, item 2, following the 2026-12-01
amendment of ADR-044 that gave `--harness harn` a `HarnSession`
(`harnsession.go`) with nowhere in the node image for it to run:
`HarnSession.PodBinary` expected a `harn` on the image's `PATH` that
the image never installed, and nothing refused a lease routed to it
on a node that could not run it. claude and codex each arrive with
their own guard against running the wrong build — npm's own package
integrity for the install, `DISABLE_AUTOUPDATER`/`check_for_update_on_startup`
against drifting after it — that a bare downloaded tarball has none
of, so harn gets a pin the image enforces by hand and the node
runtime enforces again before it ever starts one:

- **The image** (`images/node/Containerfile`). `ARG HARN_VERSION` and
  a checksum per arch, `HARN_SHA256_AMD64`/`HARN_SHA256_ARM64`, beside
  `CLAUDE_CODE_VERSION`/`CODEX_VERSION`. The install step fetches
  `github.com/runsheet/harn`'s release tarball for the build's arch,
  takes its sha256 by hand (`sha256sum`, there being no package
  manager's own integrity check for a bare tarball the way npm already
  gives claude and codex) and compares it with the pinned one before
  unpacking it to `/usr/local/bin`: a match unpacks as uv's and node's
  own steps already do; a mismatch fails the build with a line naming
  the arch, the pinned sha256 and the one the download actually
  hashed to, rather than installing a binary nobody asked for. The
  final verification `RUN` — `claude --version && codex --version`
  already — now runs `harn --version` beside them.
- **The runtime** (`internal/nodev1/harnessroute.go`). `HarnPin{Version,
  SHA256}` is `Runtime`'s own copy of the same pin, matching the
  image's; `sessionFor` refuses a lease whose brief names `harn` at
  once — before its route is even read, let alone a directory made or
  a pod started — when `Runtime.HarnPin` is nil or either field is
  blank, a `harnessError` (`cannot_run`) naming that no harn pin is
  configured. A node whose pin is set runs a routed harn lease exactly
  as it runs one on claude-code or codex.

### Tests

`internal/nodev1/harnessroute_test.go`'s `TestAHarnJobWithoutAPinIsRefused`:
a harn lease offered to a node with `HarnPin` nil, or set with only a
version or only a checksum, is handed back `cannot_run` before either
session in the rig runs a turn, its reason containing "no harn pin is
configured"; the same lease on a node whose `HarnPin` names both
fields finishes as any other harness's lease does.
`internal/sandbox/image_test.go`'s `TestContainerfileToolchains`,
unchanged by this amendment, already reads the Containerfile whole and
would catch a dropped `claude --version`/`codex --version`; the same
file's build with `HARN_SHA256_AMD64`/`HARN_SHA256_ARM64` overridden to
a value that does not match harn's real release is the manual proof of
the image's own checksum failure, naming both hashes.

## Amendment 2026-12-01: a harn pod gets its lease addresses with no signing key

Goal `a-node-runs-a-harn-goal-job`, item 3. Claude Code reaches the
node's finish-enforcement gate (`stopGate`, `stophook.go`) through a
Stop hook in its own `--settings`, and reaches `push`/`run_suite`/etc.
through the proxied node-tools MCP shim (`podServers`); codex the
same. `HarnSession` (`harnsession.go`) has no hook mechanism and no
MCP client of its own — it only ever carries whatever `SessionSpec.Env`
hands it — so a harn pod needs the gate's addresses named directly in
its environment, to dial itself, with nothing long-lived in reach if
it is ever read off the pod (a leaked bearer costs one lease; a leaked
signing key costs every lease the node ever signs again).

- **The gate gets a second route and a bearer of its own**
  (`stophook.go`). `stopGate` now carries `token` (`randomToken`, 20
  random bytes, hex) and `checkpoint` (`nodetools.Recorder.Checkpoint`,
  bound — nil-safely — by `openStopGate`), and its `handler()` serves
  `POST /checkpoint` beside the existing `POST /stop`, on the same
  socket: `handleCheckpoint` refuses anything but `Bearer <token>`
  with 401 and a reason that names no lease, decodes a `head` (and the
  work and session refs `nodetools.Recorder.Checkpoint` takes), and
  calls `checkpoint`, answering its error or `{}`. `/stop` is
  untouched — no bearer, same behaviour as before this amendment —
  since Claude's and codex's hook already reaches it with nothing
  to check.
- **Four env vars, one gate** (`stophook.go`'s `VerdictSocketEnv`,
  `CheckpointSocketEnv`, `JobTokenEnv`, `LeaseGenerationEnv`; `(*stopGate).leaseAddrEnv`).
  The gate's one socket serves both routes, so `MESH_VERDICT_SOCKET`
  and `MESH_CHECKPOINT_SOCKET` name the same path; `MESH_JOB_TOKEN` is
  the gate's own `token`; `MESH_LEASE_GENERATION` is the brief's
  `LeaseN`, carried for a harn pod to quote back on its own checkpoint
  and (eventually) finish calls. `leaseAddrEnv` answers nil without a
  gate, as a thread or a kind with no finish tool has none.
- **Wired for harn alone** (`lease.go`, `podsession.go`). `(*leasePod).run`
  takes the lease's `gate` and `leaseGen` and appends `leaseAddrEnv`'s
  four lines to the pod's `vars` unconditionally; the one caller
  (`lease.go`) passes the lease's real gate only when the lease's own
  session is a `*HarnSession` (a type assertion on the `Session`
  `sessionFor` already built), nil otherwise — claude-code and codex
  reach the same gate through their own hook and shim already, and
  never gain a token-shaped variable they have no use for. (A relay
  sidecar's harn pod is not wired this way yet: `g.path` is a
  node-host unix socket unreachable from inside a sidecar pod, which
  has no mounted proxy directory to carry it; that pod would need
  `bridgeBase()`-rooted HTTP addresses and a matching `/checkpoint`
  forward in `internal/relaysidecar`'s `Node`/`Sidecar`, alongside the
  existing `/stop` one — left for whenever a harn lease's relay is
  first a sidecar rather than a plain pod.)
- **No signing key in the pod, before or after this amendment**
  (`tools.go`). `Runtime.SigningKey` is read only by `recorderFor`,
  building the lease's `nodetools.Recorder`/`nodetools.Signer` in the
  node's own process; neither this amendment nor anything before it
  ever places it, or any other long-lived credential, in a pod's
  environment or filesystem — a harn pod's own checkpoint reaches the
  node's recorder over the gate's socket, never the key that signs its
  evidence.
- **Sizing needed nothing new**: `mesh node status`'s lease line
  (`learnedrequest.go`, `usage.go`) already keys a running lease's
  limit, request, now and peak on the brief's `Kind` and `Resources`
  alone, never its harness, so a harn job's line was already reported
  the same way a claude-code or codex job's is.

### Tests

`internal/nodev1/harnsession_test.go`'s `TestAHarnPodHoldsNoKey`: a
harn lease whose brief names the node's own result tool (never a
product finish call, as a harn kind does) captures the fake harn
process's own `os.Environ()` and asserts `MESH_LEASE_GENERATION`,
`MESH_VERDICT_SOCKET` and `MESH_CHECKPOINT_SOCKET` (the same socket)
and `MESH_JOB_TOKEN` are all present, that none of the node's own
signing key or any credential-shaped variable is, and — dialing the
checkpoint socket itself, once with its own token and once with a
wrong one — that the right token's checkpoint reaches Mesh
(`g.fake.Calls("checkpoints")`, head, generation and lease all
correct) while the wrong one is refused 401 before ever reaching it.
`internal/nodev1/learnedrequest_test.go`'s
`TestStatusLeaseLineSizesAHarnJobTheSameWay`: `TestStatusLeaseLineReportsLimitRequestNowAndPeak`'s
same case, on a brief naming `harness.harn`, reports the identical
limit, request, now and peak.

## Amendment 2026-12-04: a device lane's spec carries its own `/dev/kvm`

Goal `the-app-is-tested-on-an-emulator-lane-and-eas-from-mesh`. An
Android emulator's own hardware acceleration needs `/dev/kvm` bound
into its pod directly — a character device podman refuses as an
ordinary bind `Mount` — and nothing in `AgentSpec` named a host device
node at all.

- **`AgentSpec.Devices`** (`internal/sandbox/runtime.go`) is a list of
  host device paths, one `--device <path>` each, alongside the
  existing `Mounts`: a device lane's session names `/dev/kvm` here
  rather than as a `Mount`.
- **`DeviceArgs`** (`internal/sandbox/podman.go`) builds those flags,
  and `agentArgs` appends them right after `LimitArgs`, so a device
  lane's pod gets both its `--device` flags and its own sizing from
  the same spec.
- **Sized the same as any other `AgentSpec`.** `Devices` names the
  hardware a pod sees; `Limits` — its own `Memory`, `Limit` and
  `Priority`, as the "a container is sized by its request, its limit
  and its priority" amendment above already gives every spec — still
  decides the pod's cgroup caps. A device lane sets both on its own
  spec; neither reads from, or is shared with, a build kind's spec in
  the same pod family.
- **Nothing wires a caller's job kind to `Devices` yet.** As the
  `Limit`/`Priority` amendment above left `sandbox.Limits` unwired
  from a caller at first, this amendment is `internal/sandbox` alone:
  `AgentSpec.Devices` and `DeviceArgs` exist and are tested, but no
  job kind this node runs sets `Devices` today. Routing an emulator
  job kind's brief onto a device-lane `AgentSpec` with `/dev/kvm` is a
  later item of the same goal.

### Tests

`internal/sandbox/podman_test.go`'s
`TestAgentArgsDeviceLanePassesKVMAndOwnLimits`: a spec naming
`/dev/kvm` and its own 6g/12g/merge-path `Limits` gets `--device
/dev/kvm` and a `--memory`/`--cgroup-conf` pair computed from that
spec's own `Limits`, while a build spec beside it with no `Devices`
gets no `--device` flag and keeps its own, smaller, memory guard —
proving neither a device lane's device nor its sizing leaks onto a
build spec sharing the same function.

## Amendment 2026-12-04: a darwin Runtime, a lease's own short-lived macOS user

Goal `a-mac-node-builds-ios-and-android-apps`, item 1. A Mac mini has
no rootless Podman to put a lease in — Podman's pod, user namespace
and nftables story is Linux's alone — and building or testing a native
iOS or Android app wants the host's own Xcode and Android SDK, not a
container at all. `internal/sandbox/darwin.go`'s `DarwinRuntime`
(`//go:build darwin`) is this lane's `Runtime`:

- **CreatePod makes a dscl account**, not a pod: a `mesh-<pod>` user at
  an unused uid from 510000 up (`nextFreeUID`, read from `dscl . -list
  /Users UniqueID`), `AuthenticationAuthority ;DisabledUser;` and
  `UserShell /usr/bin/false` so nothing can log into it interactively,
  and its own home and temp directories under
  `DarwinRuntime.HomesRoot` (`DefaultDarwinHomesRoot`,
  `/var/mesh/homes`, when unset), both owned by the new uid.
- **RunAgent and StartAgent run the agent's command as that uid
  directly** — `cmd.SysProcAttr.Credential` on the child process, no
  `su`/`sudo` needed, since the runtime already runs as root to manage
  `dscl` — under `sandbox-exec` (Seatbelt), a fresh profile written for
  every run (`sandboxProfile`): broad reads, writes confined to the
  pod's own home, temp and whatever `AgentSpec.Mounts` it was given
  (read-write unless a `Mount` is `ReadOnly`), network left open. The
  environment is forced onto the pod's own `HOME` and `TMPDIR`
  (`darwinAgentEnv`) whatever the caller's own `AgentSpec.Env` guessed,
  since only this runtime knows the account it made.
- **Remove deletes the dscl account and both directories**
  (`removeUser`); a pod already removed, or never made, is not an
  error, since `Session.Close` calls `Remove` unconditionally on every
  way a session ends, sandboxed or not.
- **`internal/sandbox/darwin_other.go`** (`//go:build !darwin`) is
  `NewDarwinRuntime`'s stub everywhere else, a plain `ErrDarwinOnly`,
  so the rest of `internal/sandbox`, and every non-darwin build of
  mesh-cli, keep compiling with no `dscl` or `sandbox-exec` call ever
  linked in.

**Weaker than the Linux lane, on purpose, for now.** Podman's pod gets
its own user namespace, cgroup limits (`Limits`) and an
nftables-enforced network — the LAN, loopback and the host all
refused, only 80/443 and the DNS forwarder open ("Network enforcement"
above). The darwin lane has none of that: `Limits` is not read at all,
the Seatbelt profile allows every outbound connection (`(allow
network*)`), and the isolation is one Unix uid apart from the operator
plus whatever the profile's `subpath` rules refuse on disk — a process
running as that uid can still read every other uid's world-readable
file on the box, and nothing stops it reaching the LAN or the host.
Confining a build to its own home, temp and mounts, and keeping it off
the node's own operator account, is this amendment's whole job; being
ADR 007's network and resource isolation on a Mac mini is a later
item's. `AddSidecar`, `ExecSidecar`, `ProbeTCP`, `ListContainers`,
`ListPods`, `RemoveContainer` and `ImageExec` all answer one plain
error, `errDarwinNoContainers`: there is no service sidecar, no image
and no container store on this lane, only the one ephemeral user a pod
is. `RemoveTree` is a plain `os.RemoveAll`: unlike Podman's rootless
store, where the pod's mapped subuids own files the node user cannot
remove itself, this runtime already runs as root, so nothing a pod's
uid wrote is ever out of its own reach.

**Wired.** `mesh node run --mac-lane` opens each trusted lease's pod on
this runtime: `internal/commands/noderun.go`'s `nodeRunMacLanePods`
makes it with `sandbox.NewDarwinRuntime` (a test substitutes
`nodeRunMacLaneRuntime`, a `sandbox.Fake`, to exercise the flag with no
macOS and no root) and opens it through `node.OpenSandbox` the same way
`--sandbox` opens a rootless-podman pod, setting `Runtime.Pods` and
`Runtime.HostSuites = false` so the lease's session and its
`run_suite` steps both run as the lease's own macOS user rather than
the node's operator account. `--mac-lane` and `--sandbox` both wire
`Runtime.Pods`, to different runtimes, so passing both is refused
before any lease directory or pod is made (ADR-044's amendment covers
the kind-trust gate that still runs ahead of this).

### Tests

`internal/sandbox/darwin_test.go`'s `TestDarwinRuntimeUserLifecycle`
(`//go:build darwin`, skipped off root, so it is not compiled on Linux
at all): creates a pod, runs `whoami`/`$HOME` as its own agent
command, and checks both are the pod's own account and home rather
than the operator's or root's; then removes the pod and checks `dscl .
-list /Users` no longer names the account and its home and temp
directories are gone from disk.
`internal/sandbox/darwin_other_test.go`'s
`TestNewDarwinRuntimeRefusesOffDarwin` (`//go:build !darwin`) proves
`NewDarwinRuntime`'s stub on every platform the darwin lane does not
run on, including the Linux validation sandbox that attests this
change.

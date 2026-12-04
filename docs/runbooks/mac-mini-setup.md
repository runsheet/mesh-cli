# Runbook: bringing up a Mac mini as a Mesh node

Goal `a-mac-node-builds-ios-and-android-apps`. This is an Apple-silicon
Mac mini set up to run `mesh node run` unsandboxed, directly on its own
user: iOS and Android builds need Xcode's own simulators and codesigning
and the Android SDK's own emulator and build tools, none of which exist
inside the Linux sandbox pod (`--sandbox`, ADR-007) every other node
runs sessions in. A session on this machine reaches the host's Xcode,
JDK and Android SDK on `PATH` the same way it reaches `go` or `git`:
`mesh node run` probes for them at every register
(`internal/nodev1/toolprobe.go`, Mesh v1 spec amendment "A node reports
its toolchains and GPU") and reports whichever answer their version
command; a tool left off this page, or installed somewhere not on the
service's `PATH`, is simply missing from that report and no job that
needs it is ever offered here.

Follow this page start to finish on a fresh macOS install, signed in as
an administrator. Each step names what to run and what to check before
moving on; do not skip a check.

## Pinned versions

This runbook pins exact versions so two Mac minis set up from it end up
identical. Bump a version here and in the step that installs it
together — never one without the other.

| tool | version |
|------|---------|
| Xcode | 16.4 |
| JDK (Temurin) | 21.0.5 |
| Android cmdline-tools | 13.0 |
| Android platform | android-35 |
| Android build-tools | 35.0.0 |
| Android platform-tools | latest (rolling; no versioned channel) |

## 1. Homebrew

Everything below but Xcode installs through Homebrew.

```bash
/bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"
eval "$(/opt/homebrew/bin/brew shellenv)"
brew --version
```

Check: `brew --version` prints a version with no error.

## 2. Xcode 16.4

Mesh's node image builds binaries off the host, but iOS builds need the
*full* Xcode, not just the Command Line Tools: the simulators and
codesigning tools the CLT alone doesn't carry.

1. Sign in to the App Store with the Apple ID that manages this
   machine, or download Xcode 16.4 directly from
   [Apple's developer downloads](https://developer.apple.com/download/all/?q=Xcode)
   (an Apple Developer account is required either way).
2. Install it to `/Applications/Xcode.app`, then point the command line
   tools at it and accept its license:

   ```bash
   sudo xcode-select --switch /Applications/Xcode.app
   sudo xcodebuild -license accept
   sudo xcodebuild -runFirstLaunch
   ```

3. Install the iOS simulator runtime from Xcode's own Settings →
   Components, or:

   ```bash
   xcodebuild -downloadPlatform iOS
   ```

Check: `xcodebuild -version` prints `Xcode 16.4` and a build number —
this is the exact command `mesh node run`'s probe runs
(`toolProbes`'s `xcode` entry) to report this tool.

## 3. JDK 21 (Temurin)

Android's own build tools (Gradle, AAPT2) need a JDK on `PATH`.

```bash
brew install --cask temurin@21
```

Check: `java -version` prints `openjdk version "21.0.5"` (or later
21.0.x) on stderr — `mesh node run`'s probe reads stderr for this tool
too, since that's where `java -version` prints it.

## 4. Android SDK

```bash
brew install --cask android-commandlinetools
```

This lands the cmdline-tools under
`/opt/homebrew/share/android-commandlinetools`. Point `sdkmanager` at
platform 35, build-tools 35.0.0 and platform-tools, and accept every
license (required once, non-interactively):

```bash
export ANDROID_HOME="/opt/homebrew/share/android-commandlinetools"
export ANDROID_SDK_ROOT="$ANDROID_HOME"
yes | sdkmanager --licenses
sdkmanager "platform-tools" "platforms;android-35" "build-tools;35.0.0"
```

Add the same two exports, plus `platform-tools` and `cmdline-tools/latest/bin`
on `PATH`, to the shell profile the installing account's login shell
reads (`~/.zprofile` on a default macOS account):

```bash
cat >> ~/.zprofile <<'EOF'
export ANDROID_HOME="/opt/homebrew/share/android-commandlinetools"
export ANDROID_SDK_ROOT="$ANDROID_HOME"
export PATH="$ANDROID_HOME/platform-tools:$ANDROID_HOME/cmdline-tools/latest/bin:$PATH"
EOF
source ~/.zprofile
```

Check: `sdkmanager --version` prints `13.0` with no error — the exact
command the probe's `android-sdk` entry runs.

## 5. Keep the machine awake and self-healing

A Mac mini node must never sleep — a sleeping machine answers no
heartbeat and finishes no lease — and must come back on its own after
a power cut, since nobody is there to press the button:

```bash
sudo pmset -a sleep 0 disksleep 0
sudo pmset -a autorestart 1
```

`sleep 0` and `disksleep 0` turn off system and disk sleep entirely
(display sleep is left alone — it costs the node nothing while the
screen is off). `autorestart 1` is "Start up automatically after a
power failure" (Energy settings' own name for the same key).

Check: `pmset -g` lists `sleep 0`, `disksleep 0` and `autorestart 1`
among its settings.

## 6. The `mesh` binary

Releases are signed tag builds of `runsheet/mesh-cli`
(`docs/adr/adr-002-signed-tag-releases.md`), mirrored unauthenticated at
`runsheet/mesh`; `mesh-darwin-arm64` is the only Mac asset — there is no
Intel build.

```bash
cd /tmp
curl -fsSLO https://github.com/runsheet/mesh/releases/latest/download/mesh-darwin-arm64
curl -fsSLO https://github.com/runsheet/mesh/releases/latest/download/SHA256SUMS
grep mesh-darwin-arm64 SHA256SUMS | shasum -a 256 -c -
chmod +x mesh-darwin-arm64
sudo mv mesh-darwin-arm64 /usr/local/bin/mesh
```

Check: `mesh version` prints `mesh v<x.y.z>` and `shasum -a 256 -c -`
above printed `mesh-darwin-arm64: OK`.

## 7. Sign in

```bash
mesh node login --client-id <your estate's mesh-cli client id>
```

This starts Latchkey's device flow (RFC 8628): it prints a short code
and a URL, waits while you open the URL and approve in the browser, and
then writes the machine credential to `~/.mesh/token`. The client id is
tenant-specific — ask whoever runs your Mesh estate for it, or set it
once as `MESH_LATCHKEY_CLIENT_ID` so later logins on this machine need
no flag.

Check: the command prints `Machine "<name>" (<id>) registered in
runsheet for operator <id>` and `~/.mesh/token` exists, mode `0600`.

## 8. Install the node as a service

```bash
mesh node service install --unattended \
  --arg=--self-update \
  --arg=--connect=<tenant>/<product>
```

`--unattended` is required: there is nobody at this machine to answer a
permission prompt. `--self-update` keeps the node on the newest signed
release without anyone logging back in; `--connect` is repeatable for
more than one tenant/product. This writes and loads a launchd
`LaunchAgent` (`~/Library/LaunchAgents/io.projectmesh.mesh-node.plist`)
that starts `mesh node run` now and at every login, and restarts it on
any exit (`KeepAlive`).

Check:

```bash
mesh node service status
```

prints `io.projectmesh.mesh-node: running (pid <pid>)`.

## 9. Confirm it registered with Mesh

```bash
mesh node status
```

Check this names the node and that it is not refusing to take work (no
`taking no new lease` line for load, memory or disk). The service's own
log —

```bash
tail -f ~/.mesh/node.crash.log
```

— carries the line `mesh node v1: nodev1: registered as <node id>
(<name>)` from this start. The toolchains probed in steps 2–4 went out
silently on that same register call (`internal/nodev1/toolprobe.go`);
there is no separate local command that lists them back — a job whose
kind needs `xcode`, `java` or `android-sdk` and lands on this node is
the proof they were seen, and the reverse (steps 2–4's own version
checks all passed) is the proof before that.

The Mac mini is now a Mesh node: it claims a lease, runs its session on
Xcode, the JDK and the Android SDK installed above, and signs and
reports its own results like any other node.

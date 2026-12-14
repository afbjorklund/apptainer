# Apptainer Sandbox Engine — Implementation Plan (PoC)

**Status:** Phase 0 (spike) complete. Phase 1 (plumbing) complete.
Phase 2 (guest rootfs + exec) complete. Phase 3 (user/uid handling)
complete, using `--contain` while the virtiofs directory bind was
blocked in msb. Phase 4 (parity + directory bind mounts; **done — msb v0.8.4
supports host directory binds, verified live**) complete. Phase 5
(image/archive binds, `image-src` / `archive-src`) **implemented** — the full
apptainer bind matrix (plain dirs, ext3 images, standalone squashfs, SIF data
partitions, and tar archives) now classifies and mounts in the sandbox engine
(see §Phase 5); `image-src`/`archive-src` bind FUSE mounts are **not yet
e2e-verified** (the e2e suite needs sudo; run in CI). Phase 6 (lifecycle/
signals), Phase 7 (tests + docs) pending. Spiked on aarch64 (Ubuntu 24.04,
msb 0.8.4); amd64 required for parity.

**Scope:** An in-tree "sandbox" engine that boots a SIF inside a microVM,
via the microsandbox Go SDK (libkrun + `msb` + `libkrunfw`). Reuses the
existing apptainer front-end (CLI, config, SIF read, user mirroring) and
the existing FUSE/squashfs rootfs reader. Does not depend on OCI or on a
host `podman`/`krun` install.

**Not in scope:** OCI image path, apptainer-inside-apptainer mode,
GPU/device passthrough, network publishing, TLS interception, secret
injection, proxy plumbing, Windows/non-x64. Each has a clean error
message in the PoC; a real implementation is out of scope.

---

## Two-lane ownership model

Apptainer has two related but distinct "run in a VM" lanes. This plan
covers only the second.

- **Lane A — real OCI image in a microVM.** `podman --runtime krun`
  (or `docker --runtime runv`, or the existing `apptainer.lima` path).
  This is a user-side tooling recommendation, documented as a how-to.
  Already exists. Not part of this plan.
- **Lane B — SIF in a microVM, in-tree.** This plan. A new engine, a
  new flag, a new build tag. A first-class native apptainer feature.

The user's starting artifact (a SIF vs. a Docker image) determines which
lane they reach. They are different features, not two routes to the same
destination.

## Rationale for Lane B in-tree

- **SIF users get a native feature, not a docs pointer.** Today apptainer
  is the SIF runtime. A `--sandbox` flag that takes a SIF and boots it in
  a microVM is the natural apptainer answer.
- **Install story is clean on Ubuntu.** `libkrunfw` (the kernel + msb +
  libkrun runtime) installs as a single bundle — no distro packaging
  friction. `podman`/`krun` required a source build on Ubuntu, which is
  a real cost for the platform apptainer most lives on. B's dependency
  surface is exactly the thing that installed cleanly in the test
  environment.
- **Perf is acceptable.** Measured 1 s container vs. 2 s microVM for a
  trivial run. libkrun is not the slow-VM tax that older approaches
  were.
- **Dissolves the "cumbersome mounts" problem.** Lane A needs the SIF
  bound into a VM that is running apptainer in apptainer, with host
  bind-mount gymnastics. Lane B materializes the SIF once on the host
  and hands the result to msb as a plain dir; no in-guest mounts.
- **Deterministic squashfs read.** The SIF's squashfs partition is read
  in the guest with `squashfuse -o offset=N` over the virtiofs-delivered
  SIF file — the same FUSE mechanism apptainer uses unprivileged on the
  host, with no dependence on the host kernel squashfs driver or
  `IsUnprivileged()`. (The original "host-side read, no in-guest FUSE"
  goal was superseded during implementation; see §Non-goals.)

## Non-goals — hard boundaries

- **No setuid starter in the sandbox path.** libkrun is targeted at
  rootless. The `sandbox_engine` build tag is added to `GO_TAGS` but
  NOT to `GO_TAGS_SUID`. If rootful is needed, that's a new setuid
  helper, out of scope here.
- **No kernel/init ownership.** `msb` + `libkrunfw` own the kernel, the
  guest agent (`agentd`), and guest init. apptainer owns only the Go SDK
  dependency and the config mapping.
- **Squashfs read path.** The SIF's squashfs partition is FUSE-mounted
  in the guest with `squashfuse` (the SIF file is delivered to the guest
  over virtiofs), alongside a writable ext4 root disk
  (`WithRootDisk(Flat)` / `--sandbox-rootdisk`). This is the opposite of
  the original "no in-guest FUSE" goal — the in-guest FUSE shim is the
  current read path; the end state is a native kernel offset-mount (see
  §Future improvements).
- **No root-defaulting.** This is the explicit contrast with Docker and
  Podman, which default to running as root in the guest. apptainer
  mirrors the *host* user (the host's `/etc/passwd` is the source of
  truth, per apptainer's identity model) and never selects a user out of
  the image and never defaults to root. See §Phase 3.
- **No Docker/OCI image *execution*.** The artifact is always a SIF —
  OCI execution is Lane A, a separate deliverable. (The *boot base image*
  is temporarily an Alpine OCI image, `alpine:3.25` — a proof-of-concept
  stand-in; the long-term plan is an Apptainer-shipped ext4, see §Future
  improvements.)
- **Linux only.** No Windows or macOS. Both x86_64 and aarch64 are
  supported; the PoC was developed and verified on aarch64.

## Dependency posture

Direct deps added (currently indirect in `go.mod`; will become direct
once the tag-gated code lands):

- `github.com/superradcompany/microsandbox/sdk/go v0.8.4`
- `github.com/superradcompany/microsandbox/sdk/go/core v0.8.4`

Apache-2.0 — compatible with apptainer's license. Runtime deps
(`msb`, `libkrunfw`, kernel) are provisioned by `EnsureRuntime` /
`runtime_install` as a single bundle — no distro packaging required.

`LICENSE_DEPENDENCIES.md` updated via `scripts/update-license-
dependencies.sh` per `AGENTS.md`.

## Build tag

New tag: `sandbox_engine`. Added to `GO_TAGS` (non-setuid build).
NOT added to `GO_TAGS_SUID` for the PoC.

## CLI surface (PoC)

```
apptainer run   --sandbox [flags] <sif> [args...]
apptainer exec  --sandbox [flags] <sif> [args...]
apptainer shell --sandbox [flags] <sif>
apptainer test  --sandbox [flags] <sif>
```

New flags (error in non-sandbox mode; ignored when `--sandbox` is not
set):

- `--sandbox-cpus <N>` — default **1**
- `--sandbox-mem <MB>` — default **1024** (1 GiB). Explicitly NOT the
  msb libkrun default of 512 MiB, which is the OOM cliff for real
  runscripts.
- `--sandbox-rootdisk <MB>` — managed upper layer size, default **2048**.
- `--sandbox-quiet` — suppress sandbox-level log output (→
  `WithQuietLogs`).
- `--sandbox-label KEY=VAL` (repeatable) — for `WithLabels`.

Not implemented in the PoC: `--sandbox-port`, `--sandbox-gpu`,
`--sandbox-net`, `--sandbox-secret`, `--sandbox-proxy`,
`--sandbox-intercept-tls`. Each fails with a clear
"not supported in sandbox mode" error.

## Code seams

The sandbox engine is a **Go replacement for the C `starter`** — it
does *not* go through `cmd/starter/main_linux.go` nor the per-engine
`Operations` registry (`internal/pkg/runtime/engine/engine_linux.go`).
That registry is the seam for in-namespace engines whose lifecycles
map onto the C starter's four stages (stage1 / stage2 / master /
rpc-server); a microVM's single coherent lifecycle (create → exec →
monitor → cleanup) is better modelled in-process from the launcher.

Load-bearing points (verified in Phase 1):

- `mlocal/frags/go_common_opts.mk` — `sandbox_engine` added to
  `GO_TAGS` (non-setuid). `GO_TAGS_SUID` deliberately untouched.
- `pkg/runtime/engine/sandbox/config/config.go` — the public,
  build-agnostic `Config` struct. No SDK import.
- `pkg/runtime/engine/sandbox/sandbox_sandbox.go` —
  `//go:build sandbox_engine`; `Exec(ctx, *Config) → (int, error)`.
  Blank-imports the microsandbox SDK to keep it a first-party dep.
  Currently returns `errNotImplemented`.
- `pkg/runtime/engine/sandbox/sandbox_no_sandbox.go` —
  `//go:build !sandbox_engine`; `Exec` returns `errNotBuilt`.
- Two files share a package (`sandbox`) but are **mutually exclusive**
  by build tag; the untagged build has no SDK dependency.
- `internal/pkg/runtime/launch/launcher_sandbox.go` —
  `Launcher.execSandbox` builds the `Config` from `launchOptions` and
  calls `sandbox.Exec`.
- `internal/pkg/runtime/launch/launcher_linux.go:Exec` — branches
  early when `l.cfg.Sandbox` is true.
- `internal/pkg/runtime/launch/options.go` — four `OptSandbox*`
  functions, `launchOptions.Sandbox*` fields.
- `cmd/internal/cli/sandbox_action_flags.go` — the four new CLI
  flags (`--sandbox`, `--sandbox-cpus`, `--sandbox-mem`,
  `--sandbox-rootdisk`).
- `cmd/internal/cli/action_flags.go` — declares the backing
  variables and registers the flags against the action command set.
  `actionFlags.go` variables for `sandbox*` names are **distinct**
  from `build.go`'s `buildArgs.sandbox` and `pull.go`'s `pullSandbox`
  which are in *different* scopes (struct field, and different local
  var for `pull`'s `--sandbox` flag — see `build.go:48`,
  `pull.go:41-44`).
- `cmd/internal/cli/actions.go` — wires
  `launch.OptSandbox*` into `launchContainer`.

**Phase 2 seams (for when rootfs materialization lands):**
- `internal/pkg/image/unpacker/squashfs.go` (`ExtractAll`) — reuse the
  existing unprivileged squashfs extraction. This is the read-only
  lower; **not** a re-pack into ext4.
- `internal/pkg/runtime/launch/launcher_linux.go:prepareImage`
  (line ~1442) — currently used by the namespace path to
  FUSE-extract / unsquash the SIF. The sandbox path will have its
  own equivalent (or reuse it with a forced unprivileged flag) so
  that the lower is materialised on host, then passed to the engine
  as a dir. The exact surface is TBD in Phase 2 (see the gating
  item above).

## Implementation phases

### Phase 0 — Spike (verify the gating question) **DONE**

**Purpose:** answer the one open question that decides whether B is
"plumbing" or "a different design".

**Question:** does `WithImage(<dir>)` +
`WithRootDisk(m.RootDisk.Managed(N MiB))` give a writable overlay upper
over the read-only dir, rootless, with no in-guest kernel-squashfs and
no in-guest FUSE, with `apptainer` runscripts executing correctly?

**Location:** throwaway Go program in `/tmp/opencode`, not in the repo.

**Checks:**

- Dir rootfs boots.
- Writable upper visible in-guest to a non-root user (`mkdir /tmp/x`
  succeeds, persists past an `exec`).
- SIF-extended files (i.e. a custom `%runscript` from an SIF data
  partition) visible at the expected path when we pre-extract the data
  partition into the dir on the host.
- E2E time: boot + `exec echo ok` + `Stop` + `Close` + `RemoveSandbox`.
- `WithUser("<name>")` — name resolution vs. numeric uid.
- `WithExecTTY(true)` + `WithExecStdinPipe()` — interactive shell path
  for `apptainer shell`.

**Exit criteria:**

- Pass → Phase 1.
- Fail → revisit scoping. Alternate rootfs strategy (a prebaked ext4
  image passed via `WithImageDisk`, or a different layer model) is a
  bigger lift and needs to be re-planned.

**Findings (spike complete, aarch64 / Ubuntu 24.04 / msb 0.8.4):**

The gating question **FAILS as literally written.** The plan's assumed
primitive, `WithImage(<dir>) + WithRootDisk(Managed(N))`, is not a
working route:

- `WithImage(<dir>)` is treated as an **OCI registry reference** — msb
  tries `docker.io/library/<dir>` and errors `Not authorized`. It is
  NOT "a host directory is a valid image path" (confirmed from the
  docs too: "valid only with `WithImage` when the image resolves to an
  OCI reference").
- `WithRootDisk(RootDisk.Managed(N))` is **valid only for OCI images** —
  attaching it to a disk image hard-errors:
  `root_disk() is only valid for OCI images`.
- `WithBindRootfs(dir)` does boot from a host dir, but guest-side
  `execve` of any binary (static or dynamic) fails `EACCES` — no usable
  shell/exec path. **Dead end for runscript/shell/exec.**

The **working** rootfs primitive is the plan's stated fallback:

- `WithImageDisk(<path>, "ext4")` — a **writable ext4 disk image**
  attached as the guest rootfs. Verified **rootless**, exec-able
  (`/bin/sh`, `uname`, `nproc` all run in-guest), **no in-guest
  kernel-squashfs, no in-guest FUSE**.
- The **disk image must have a recognized extension** — `.raw`, `.qcow2`
  or `.vmdk` (a `.img` file is rejected: "unrecognized disk image
  extension").
- The ext4 image **is already the writable upper** (no separate overlay).
  `mkdir` + write + read-back persists across separate `exec`s in the
  same sandbox (`/tmp/persist-1/first` survived two execs).
- **Resource pass-through is honored**: `WithCPUs(2)` → `nproc == 2`;
  `WithMemory(1024)` → `MemTotal` ≈ 1005 MiB in-guest.
- **Non-zero guest exit is a clean `ExecOutput.ExitCode()` (not a Go
  error)**: `Shell "exit 42"` returned `exit=42 success=false`.
- **TTY/stream path works**: `ExecStream(..., WithExecTTY(true),
  WithExecStdinPipe())` — stdin round-tripped, stdout streamed
  (`started` → `got-line: hello-from-host-stdin` → `done`).
- **`WithUser`:** numeric `uid:gid` (`"1000:1000"`) is the safe,
  unambiguous form (name form is plausible but unverified — the spike
  hit unrelated name-validation/disk-conflict on those). Omitting
  `WithUser` runs as **root (uid 0)**, so the no-root-default rule
  (`§Non-goals`) MUST be enforced by apptainer selecting the SIF's
  non-root user and always passing `WithUser("uid:gid")`).
- `WithImageDisk` on a **reused image at the same path** errors
  `"already attached with an incompatible disk mode"` — one disk image
  instance per sandbox (use distinct copies/paths or re-create the
  image).
- **erofs would not help** (settling the ext4-vs-erofs question): it is
  read-only like squashfs, and msb only forms/grows the writable layer
  as `upper.ext4`; erofs is used only as a read-only *lower* in the OCI
  path. For our writable image, **ext4 is required** — no erofs benefit.

 **Revised rootfs strategy (Phase 2/3) — two-layer, no repack:**

 - **Read-only lower** = the SIF's squashfs partition, delivered into the
   guest **as a read-only host dir** (host-side FUSE or `unsquashfs` on
   the host) and mounted in-guest at a guest path such as
   `/opt/sif-lower`, **not** as the guest rootfs. Host-side FUSE; no
   in-guest kernel-squashfs, no in-guest FUSE.
 - **Writable upper** = a **minimal ext4 image we create** with
   `mkfs.ext4`, holding only a few guest-side files (e.g. the
   scratch/tmpfs the bare SIF content doesn't carry; the user's home
   bind; the writable scratch). *Not* a bundled distro; *not* the SIF
   content. This is the one ext4 we create, and it's small.
 - **In-guest composition** = the guest's `/` is the overlay /
   merged view of the two (e.g. overlayfs lower=ro SIF lower + upper=writable
   ext4, or the SDK's equivalent "image + writable upper" pair). The
   SDK call for this composition is the remaining item we have not yet
   verified in the spike — see §Phase 2 gating.
 - **Driver**: a **Go replacement for the C `starter`** in `internal/pkg/
   runtime/engine/sandbox/`, driven directly by the launcher
   (`launcher_sandbox.go`) when `--sandbox` is set. It does *not* go
   through `cmd/starter/engines/*` nor the C starter. Same slot
   (engine entry, `CreateContainer`, `MonitorContainer`,
   `CleanupContainer`, `StartProcess`), but in Go, because the C
   starter's four stages (stage1 / stage2 / master / rpc-server) don't
   map to a microVM's single coherent lifecycle.
 - **User**: from the SIF's own `/etc/passwd`, passed as
   `WithUser(uid:gid)` — same selection as the namespace flow
   (mirror the caller; do not default to root).
 - **Runscripts**: same `/.singularity.d/actions/{run,shell,exec,test}`
   as the namespace flow, executed in-guest by the SDK.

 **What we do NOT do** (rejected earlier):

 - No repack of the SIF content into an ext4 (repack was explicitly
   rejected; the SIF is the ro lower, not a prebaked ext4).
 - No in-guest FUSE for the SIF itself (FUSE is host-side).
 - No bundled distro (we create a small ext4 *upper*; the *lower* is
   the SIF content; the kernel/init/agentd come from the downloaded
   `msb`/`libkrunfw` bundle — that is a runtime, not a distro).
 - No `WithImage(<dir>) + WithRootDisk(Managed)` (Phase 0 showed this
   is not a working route).
 - No `WithBindRootfs(dir)` (Phase 0 hit EACCES exec; not a valid
   rootfs).
 - No `WithImage("alpine")` / `WithImage("python")` base-OS (would
   require us to bundle a Linux distro; not our artifact).

 **Spiked on aarch64; amd64 parity not yet verified** (keep arch-agnostic
 — no x86_64 gate).

### Phase 1 — Plumbing (skeleton, no functional change yet) **DONE**

The sandbox engine does **not** go through the C `starter`, so there
is no `cmd/starter/engines/sandbox_linux.go` and no `Operations`
implementation. Instead it is driven directly by the launcher in Go.

1. **`mlocal/frags/go_common_opts.mk`**: `sandbox_engine` added to
   `GO_TAGS` (non-setuid). `GO_TAGS_SUID` intentionally untouched.
2. **`pkg/runtime/engine/sandbox/config/config.go`**: public
   build-agnostic `Config` (resource defaults: `CPUs`, `MemMiB`,
   `UpperMiB`, `Interactive`, `Instance`, `Command`, `User`,
   `TargetUID/GID`, `Env`, `Labels`, `HomeDir`, `RunscriptTimeout`,
   `Quiet`). No SDK import, so it's usable from the CLI and launcher
   in both tag-flavoured builds.
3. **`pkg/runtime/engine/sandbox/{sandbox_sandbox,sandbox_no_sandbox,_
   error,_notimpl}.go`**: the engine entry point, split by build
   tag into
   - `sandbox_engine`: blank-import the microsandbox SDK (establishes
     it as a first-party tag-gated dep) and `Exec(ctx, *config.Config)
     → (int, error)` returns `errNotImplemented` for now.
   - `!sandbox_engine`: `Exec` returns `errNotBuilt` with a clear
     "rebuild with `sandbox_engine`" message.
4. **`internal/pkg/runtime/launch/{options.go,launcher_linux.go,
   launcher_sandbox.go}`**:
   - `launchOptions` gains `Sandbox`, `SandboxCPUs`, `SandboxMemMiB`,
     `SandboxUpperMiB` plus the matching `Opt*` functions.
   - `Launcher.Exec` branches at the top when `l.cfg.Sandbox`;
     `execSandbox` builds a `config.Config` (with the defaults) and
     hands off to `sandbox.Exec`.
5. **`cmd/internal/cli/{action_flags.go,sandbox_action_flags.go,
   actions.go}`**: add the four action flags
   (`--sandbox`, `--sandbox-cpus` default 1, `--sandbox-mem` default
   1024 MiB, `--sandbox-rootdisk` default 2048 MiB) and wire
   `launch.OptSandbox*` into `launchContainer`.
6. **`go.mod` / `go.sum`**: the microsandbox SDK module is a **direct**
   dependency (the tag-gated blank import keeps it there under
   `go mod tidy`); `github.com/superradcompany/microsandbox/sdk/go /
   core v0.8.4`.
7. **`LICENSE_DEPENDENCIES.md`**: add the two SDK modules. The
   `LICENSE_DEPENDENCIES.sh` script's `go-licenses report` call needs
   to honour `GOFLAGS` / the build-tag set so it picks up
   tag-gated deps (see §CI Gates).

**Verified in this session:**

- `go build -tags sandbox_engine ./cmd/apptainer` → binary builds.
- `go build` (without `sandbox_engine`) → binary builds.
- `apptainer exec --sandbox <sif>` on the tagged binary:
  `FATAL: while executing in sandbox: the sandbox (microVM) engine is
  being implemented and is not yet capable of launching an image`,
  exit 255. ✔
- `apptainer exec --sandbox <sif>` on the untagged binary:
  `FATAL: while executing in sandbox: this Apptainer build was
  configured without the sandbox (microVM) engine; rebuild with the
  sandbox_engine build tag, or run without --sandbox to use the user
  namespace engine`, exit 255. ✔
- Tagged + default `sylog` path: `sylog.Errorf` correctly writes to
  stderr in the tagged build. ✔

**Deliverable achieved:** `go build ./...` clean for both tag
sets; the sandbox engine is registered, selectable, and returns a
clear "not yet implemented" / "not built" error. The CLI wires
`--sandbox` + three resource flags through to the engine entry
point. Phase 1 is **complete** and ready for Phase 2 (rootfs
materialization — see §Phase 2 above).

### Phase 2 — Guest rootfs + exec **DONE**

### Findings (implementation complete)

The composition was done **in-guest**, not host-side. The SIF file is
bound read-only into the guest as `/sif.img`; the boot base image then
squashfuse-mounts its squashfs partition over that file (offset from the
SIF descriptor) and forms the writable root as an overlay
(lower=SIF squashfs, upper=writable ext4 flat root), and `chroot`'s into
the merged root to run the SIF's own action as the first non-root user
from the image's `/etc/passwd`. No host-side extraction / re-pack.

- Engine: `pkg/runtime/engine/sandbox/sandbox_sandbox.go`
  (`Exec(ctx, *config.Config) → (int, error)`), `//go:build sandbox_engine`.
- Script + quoting helpers: `sandbox_engine_script.go`,
  `sandbox_internal.go` (both `sandbox_engine`-gated; `apptainerEnv`,
  `shellSingleQuote`, `actionShellString`, `resolveSquashfsOffset`).
- Launcher: `internal/pkg/runtime/launch/launcher_sandbox.go` —
  `execSandbox` builds the `Config` and propagates the guest exit code
  via `os.Exit(code)` (the SDK returns the code rather than exec'ing).
- Verified (tagged binary, aarch64): `exec` output, `id` shows the SIF
  non-root user, `APPTAINER_RUNTIME=sandbox` env set, and a guest
  `exit 42` surfaces as host RC=42. Unit tests green for both tag sets;
  `sandbox` package lint-clean. (`e2e/` suite needs sudo; left for CI.)
- Note: `launcher_linux.go:906,1471` gofumpt/gosec hits are pre-existing
  upstream (not from Phase 1/2), verified against `main`'s lint.

The sub-tasks below were the *original* plan (host-side materialisation);
the in-guest approach above is what was actually implemented and is
strictly less work (no host extraction).

**Deliverable:** a SIF launches in a sandbox with the SIF content as
the guest's read-only `/`, a writable upper, and a custom
`%runscript` from the SIF's `.singularity.d` data partition
exec'ing in-guest without any in-guest FUSE or in-guest
kernel-squashfs.

**Sub-tasks:**

1. **Host-side SIF rootfs to a dir.** Reuse the existing
   FUSE/squashfs path (the same code the namespace flow uses when
   `IsUnprivileged()` holds and squashed kernel-mount would fail).
   Force the unprivileged branch for the sandbox engine regardless
   of `AllowSetuidMountSquashfs` and `IsUnprivileged()`. The result
   is a host dir we can point at as the read-only lower — **not**
   a re-packed ext4.
2. **Create the writable upper.** A small `mkfs.ext4` volume
   (`.raw` / recognized by the SDK) sized by
   `--sandbox-rootdisk` (default 2 GiB). It holds the few guest-side
   files the SIF content doesn't carry (see below: scratch, the
   home mount, the overlay workdir).
3. **SDK composition (the unverified item).** The spike only
   exercised `WithImageDisk(ext4)` as a self-contained, already-
   writable image. The **composition we actually want** is:
   read-only SIF lower (as a mountable host dir) + separate
   writable ext4 upper, merged as the guest's `/`. We still need a
   small Phase 2 gating spike to confirm the exact SDK surface:
   either (a) `Mount.Bind(hostDir, "/opt/sif-lower", {Readonly:true})`
   + `WithImageDisk(upper, "ext4")` + an in-guest (or agent-side)
   `mount -t overlay -o lowerdir=/opt/sif-lower,upperdir=/upper,workdir=/work /`;
   or (b) the SDK has a first-class "ro-rootfs + managed-upper" pair
   that maps to exactly this (to be discovered in the `With*` surface);
   or (c) a different composition. The spike's
   `WithBindRootfs` EACCES hit does **not** apply to (a), because
   (a) keeps the ext4 as the real rootfs and binds the SIF at a
   nested path.
4. **User + runscript.** The SIF's `/.singularity.d/actions/*` and
   `/etc/passwd` come from the read-only lower; the user's home bind
   and writable scratch come from the upper. The exec is the
   SIF's own runscript, as the SIF's non-root user (Phase 3
   details).
5. **Do not** modify `SetuidMountAllowed` or
   `AllowSetuidMountSquashfs` for this engine.

### Phase 3 — User / uid handling **DONE**

> **Revised.** The original bullet list below assumed the engine would
> *select* the executing user out of the SIF's `etc/passwd`. That was a
> flaw: apptainer's identity model is to **mirror the host user** (the host's
> `/etc/passwd` is the source of truth), never to pick a user out of the
> image, and never to default to root. The engine therefore resolves the
> caller from the host and *patches* the guest `etc/passwd` / `etc/group`
> with that row. There is no `--user` flag and no SIF-side user selection.

**Implemented:**

- **Caller identity from the host.** `sandbox.CallerFromHost()` (untagged)
  resolves the calling user via `user.CurrentOriginal()` (the same lookup the
  container engine uses — works for static builds, returns the original user
  under a mapped namespace). Never root by selection, never out of the image.
- **Guest `etc/passwd` / `etc/group` patching.** The in-guest script rewrites
  the caller's row (replace the same-uid/gid row, else append) so the guest
  always has a usable entry for the caller; the guest is then started with
  a small `sandbox-helper` setuid binary (chroot + setgid + setuid + exec)
  that drops to the caller — the caller exists because we just wrote its row,
  not because the image happened to define it. Host identity wins, mirroring
  `internal/pkg/util/fs/files/passwd.go`.
- **Interactive `shell` lands in the caller's home.** The engine resolves the
  caller's shell from the (patched) image `etc/passwd` (falling back to
  `/bin/sh`), and starts it in the caller's home directory (`cd ~`), matching
  `--contain` behavior of the container engine (cwd → home → `/`). The
  prompt is `Apptainer> ` (the container engine's default, from the image's
  `/.singularity.d/env/99-base.sh`).
- **Home directory.** The caller's home dir is always created + `chown`ed in
  the writable upper so the shell has a real home (works under `--contain`).
  A host-home *bind* (share the real `$HOME` contents, the apptainer default
  per §Non-goals) is implemented but **blocked on virtiofs directory binds in
  msb** (see §Open items); the SIF *file* bind works, a host *directory* bind
  currently does not. `--contain`/`--nohome` suppress the bind.
- **Unsupported feature gating (PoC).** `--nv`/`--nvccli`, `--rocm`,
  `--device`, `--cdi-dirs`, and `--intelhpu`/`--net` pass cleanly with a
  "not supported in sandbox mode yet" error. Better messages when a flag is
  silently unused come in a later hardening phase.
- **Interactivity follows the terminal, not the action.** `exec` runs the
  action as a PTY (`ExecStream` + `WithExecTTY(true)` +
  `WithExecStdinPipe()`) **whenever the host stdin+stdout are terminals** —
  exactly like the container engine, which attaches the TTY to the whole
  thing and does not special-case `shell`. This is what makes `run` (whose
  default runscript execs a shell) and `shell` both stay alive on a TTY.
  Non-TTY (piped/captured) invocations fall back to a blocking `Exec`.
  Host terminal is put in raw mode so Ctrl-C/D/EOF reach the guest.
- **`/dev` in the guest.** The SIF's `/dev` is an empty placeholder and the
   caller is non-root, so the guest can't create device nodes. The engine
   bind-mounts the VM's real `/dev` over the merged root's `/dev` (as root,
   before the `sandbox-helper` drops privileges), so the caller's shell has
   `/dev/null`, `/dev/tty`, etc.

**Deliverable achieved (Phase 3):** `apptainer shell --sandbox --contain
<sif>` and `apptainer run --sandbox --contain <sif>` both start an
interactive shell that **stays alive** on a TTY, run as the caller's uid
(not root), in the caller's home, with `id`/`HOME`/`whoami` correct.
`apptainer exec --sandbox <sif> <cmd>` runs the command as the caller (the
common non-interactive path, e.g. `... sh -c 'id; echo HOME=$HOME'`).

**Still not at full container parity (open items — see below):**

- `run`/`exec` still land in `/` (not the home) and the shell they start
  shows the default `sh` prompt `\w \$ ` rather than `Apptainer> ` — because
  the shell the action script starts resets its own `PS1`. The *shell* action
  is correct (`Apptainer> `, cwd = home). Closing this for all actions means
  porting the container engine's `action_script.sh` env/PS1 pin (its
  `PROMPT_COMMAND` block) into the guest.
- Sharing the real `$HOME` *contents* (vs. an empty owned dir) is blocked
  on virtiofs **directory** binds in msb (see §Open items).

**Original (superseded) plan — for the record:**

- ~~Default the executing user to the first non-root entry in the SIF's
  extracted `/etc/passwd` that has a valid shell.~~ (flaw — see revision note)
- ~~Support `--user <uid-or-name>` from the SIF passwd.~~ (not part of the
  apptainer model; the caller is always the host user)
- ~~Pass UID+GID via `WithUser`/`WithExecUser`.~~ (we patch the guest
  `etc/passwd` and `chroot … su`, which is what the container engine
  effectively does)

### Phase 4 — Parity + bind mounts

These are the gaps between "Phase 3 done" and full container parity. They are
**engine-side**, no new CLI surface. Phase 3 was completed under `--contain`
while the virtiofs *directory* bind was blocked in msb; that blocker is now
gone (msb v0.8.4 `Mount.Bind(dir)` works — verified live), so this phase is
the re-run of the home share plus general `-B`/`--bind`.

1. **Directory bind mounts (home + `-B`/`--bind`).** msb v0.8.4
   `Mount.Bind(dir)` bind-mounts host *directories* via virtiofs (the
   Phase 3 blocker — now gone, verified live), so the engine:
   - Re-enables the caller's `$HOME` share (virtiofs bind → in-guest
     `mount --bind` into the merged root) when `--contain`/`--nohome`
     are not set.
   - Adds `-B`/`--bind` (`source:dst[:ro]`), where the source is a host
     *directory*: virtiofs-bound and bind-mounted into the merged root.
    - `image-src`/`archive-src` source binds are **Phase 5** — the source
      need not be a directory; it may be an image file or a tar archive.

   The in-guest FUSE mount of the SIF *rootfs file* (the Phase 2
   `squashfuse -o offset=N` step) is unchanged: msb's virtiofs bind still
   delivers that file to `/sif.img`.
2. **`run`/`exec` prompt + cwd parity.** The *shell* action already starts
   the caller's shell in the caller's home with `PS1="Apptainer> "`. The
   *run/exec/test* path does not, because the shell the action script
   starts resets its own PS1 and can start in `/`. **Action:** port the
   container engine's `action_script.sh` `PS1`/`PROMPT_COMMAND` pin
   (see `internal/pkg/runtime/engine/apptainer/process_linux.go:222-229`)
   into the in-guest launch, and set the cwd the same way the container
   engine does (host cwd → home → `/`, `launcher_linux.go:1375-1395`).
   The *shell* action is already correct; this closes the gap for
   `run`/`exec` shells.
3. **`--contain` semantics beyond home.** The container engine's
     `--contain` empties *both* home and tmp, and drops some bind paths
     (`launcher_linux.go:360-363,1033`). Sandbox currently only suppresses
     the home bind. **Action:** match the rest of `--contain` behavior.

**Deliverable:** `shell`/`run`/`exec`/`test` all give a live interactive shell
on a TTY as the caller in the caller's home with the `Apptainer> ` prompt;
the caller's real `$HOME` and `-B`/`--bind` (plain directory) binds are
shared; `--contain` matches the container engine (empty home + tmp).

### Phase 5 — Image and archive bind mounts (`image-src` / `archive-src`) **IMPLEMENTED**

The apptainer bind model goes beyond plain directories to image-file and
archive-file source bind options. These map to two mount strategies. The
approach used (verified in Phases 2/3 that the FUSE-in-guest path works for
the SIF rootfs) is the **FUSE-in-guest** route for *all* image/archive
kinds: the source **file** is delivered to the guest over virtiofs
(`msb.Mount.Bind(file)` — the same primitive that already delivers the SIF
rootfs file at `/sif.img`), and the in-guest engine FUSE-mounts it over a
deterministic mountpoint before binding the requested sub-path into the
merged root.

In every case the source **file** reaches the guest over virtiofs
(`msb.Mount.Bind(file)` — the same primitive that already delivers the SIF
rootfs file at `/sif.img`), and the in-guest engine FUSE-mounts it over a
deterministic mountpoint before binding the requested sub-path:

- ext3/ext4 `image-src=` → `fuse2fs [-o ro] -f file dir`.
- standalone squashfs `image-src=` → `squashfuse -f file dir`.
- SIF data-partition `image-src=` → `squashfuse -o offset=N -f file dir`.
- tar `.tar`/`.gz`/`.xz`/… `archive-src=` → `archivemount -o readonly file dir`.

The FUSE-in-guest approach is kept (not replaced) because msb's upstream
kernel-mount support is erofs-only and SIF-partition-specific — the FUSE
generalisation covers all source kinds today and remains valid as the
portable fallback. (The alternate `Mount.Disk` ext3 path was considered but
not used: it is SIF/ext4-specific and does not cover squashfs or archives.)

**Implemented:**

- **Classify on the host** (in the launcher, before the engine runs):
  `classifyBindSource` (in `launcher_sandbox.go`) inspects each `-B`/`--bind`
  spec. An explicit `image-src=`/`archive-src=` option is honoured
  directly; otherwise the host source is stat-sniffed — a directory is a
  plain dir bind, and a file is opened with `pkg/image.Init` to select
  image (SIF data partition / standalone squashfs / ext3, `buildImageBinding`
  records the first data partition's `Offset` + filesystem, with `id=`
  selecting a partition via `selectDataPartition`) or tar
  (`buildArchiveBinding`). The result is a `config.Binding` carrying
  `Kind`, `SubPath`, `Offset`, and `Fstype`.
- **Engine dispatch** (`sandbox.Exec`): each bind still
  virtiofs-binds its host source under a distinct `/host-bind-N` guest path
  (owner-pinned, RO-honoured). File binds additionally pass `FSType`,
  `Offset`, and `SubPath` to the in-guest script.
- **In-guest FUSE** (`bindMountCommand` in `sandbox_engine_script.go`): for a
  file bind the script (a) ensures the FUSE tool is present (`apk add` on
  miss — squashfuse/fuse2fs are in the Alpine community repo; archivemount
  ships with apptainer), (b) FUSE-mounts `Src` into `/binds/<src>` with the
  right flags (`-o offset=N` for SIF partitions, `-o ro` for ext3-ro,
  `-o readonly` for archives), (c) polls briefly for the mountpoint to
  populate, then (d) `mount --bind`s the requested sub-path into
  `/merged/<dst>` (RO for squashfs/archives always, ext3 per the user's
  option). Plain dir binds keep the Phase 4 path unchanged. A bind failure is
  non-fatal (matches the home bind), so one malformed source does not abort
  the container.

**Deliverable (met, pending e2e):** the full apptainer bind matrix classifies
and mounts in the sandbox engine: plain dirs, ext3 files, standalone
squashfs, SIF data partitions, and tar archives. The FUSE-in-guest squashfs
and archive mounts are exercised by the *unit* tests (script generation); live
`apptainer exec --sandbox -B <sif>:/x:image-src=/` / `-B <tar>:/y:archive-src=/`
verification is a Phase 7 e2e item (needs sudo / the installed binary / a
microVM host).


### Phase 6 — Lifecycle, IPC, signals **IMPLEMENTED**

**Implemented:**

- **New flags (this phase):** `--sandbox-quiet` (→ `WithQuietLogs`; the
  engine already applied it when `cfg.Quiet`) and a repeatable
  `--sandbox-label KEY=VAL` (→ `WithLabels`). `--runscript-timeout` (already
  a `run` flag) is now honoured: the launcher parses it into
  `config.RunscriptTimeout` and the engine maps it to `WithExecTimeout`
  (guest-side kill of the in-guest action) **and** `WithMaxDuration` on the
  sandbox (host-side cap on the VM's total runtime).
- **Signals:** in the engine (`sandbox_sandbox.go`), a `stopTermination`
  guard intercepts host SIGINT/SIGTERM/SIGHUP. On the first one it (a)
  cancels the in-flight exec context (unblocking `sb.Exec` / the `Recv` loop)
  and (b) issues `sb.Kill` to stop the microVM. On a TTY, SIGINT is *not*
  intercepted locally — Ctrl-C reaches the guest through the pty (the
  interactive path already does raw-mode + `WithExecTTY(true)` +
  `WithExecStdinPipe()`); only SIGTERM/SIGHUP are intercepted there. Verified
  live: `kill -TERM <apptainer-pid>` stops the VM and apptainer exits.
- **Lifecycle:** one-shot launches use `msb.CreateSandbox` under a unique
  name and `teardownSandbox` (Stop → Close → RemoveSandbox, in that order, as
  the SDK docs require) on exit. Instance mode uses
  `msb.ConnectOrCreateSandbox` (idempotent re-attach) under the
  deterministic name `apptainer-sbx-instance-<name>`, with `WithDetached()`
  + `WithEphemeral(false)` so the VM outlives the process; on return it
  releases only the handle (`sb.Close()`) and does *not* Stop/Remove.
- **Stream IPC:** interactive sessions stream `sb.Recv` events, pumping
  stdout → `os.Stdout` and stderr → `os.Stderr` in real time (existing,
  re-verified); non-interactive sessions collect via `sb.Exec`. Unchanged in
  this phase.

**Not done (deliberate / deferred):**

- **Instance stop / `instance list` integration:** the microVM instance is
  started and persisted, but `apptainer instance stop <name>` does yet drive
  `sb.Stop`/`RemoveSandbox` for it, because apptainer's instance registry
  (`internal/pkg/instance`) is keyed by *host PID* (`File.Pid`/`File.PPid`,
  `isExited()` = "is that process alive") whereas a microVM sandbox has no
  host process to track — it is identified by its sandbox *name*. Making
  `instance list`/`stop` work for microVM instances needs a small,
  backward-compatible extension of that shared API (e.g. a per-engine
  identifier such as a `SandboxName` field alongside `Pid`, plus a
  per-engine "is it alive / stop it" seam; container instances keep using
  `Pid` and leave the new field empty). That change touches the
  `apptainer_engine`-shared surface, so it is deliberately a separate,
  compatibility-preserving follow-up rather than part of this sandbox-only
  phase. Start-only instance mode is the PoC deliverable.
- **`MonitorContainer` status polling** (`sb.Status` / `WaitForStatus`): not
  needed for the PoC run/stop flow (the exec completion and the signal
  paths above already gate the lifecycle).

**Deliverable (met, pending e2e):** full action set (run/shell/exec/test)
works in the sandbox engine with the new flags, timeout, and signal
handling; instance start mode is a best-effort plumbing. E2E smoke tests are
a Phase 7 item (needs sudo / the installed binary / a microVM host).

### Phase 7 — Tests + docs

- **Unit tests** (table-driven per `AGENTS.md`,
  `stretchr/testify`): config round-trip, flag parsing, rootfs path
  resolution, user selection logic, FUSE-extraction branch selection.
- **E2E tests** under `e2e/` per `e2e/README.md` conventions. New
  group `e2e/SEQ/ACTIONS/sandbox`:

  - basic shell, run, test, exec
  - user mirroring (caller uid in the guest)
  - default 1 GiB; OOM kill at `--sandbox-mem 512`
  - `--sandbox-cpus 2` observable via `nproc` in-guest
  - writable upper: `mkdir /tmp/x` in a run, verify persistence across
    runs in the same sandbox
  - custom `%runscript` from the SIF data partition executes
  - exit code non-zero is surfaced (not treated as a Go error)
  - `--instance` + `apptainer instance stop`
  - `--nv` fails cleanly with "not supported in sandbox mode yet"
  - `--net`/`--nv`/ports all fail cleanly
  - `--sandbox-quiet` reduces log output

- **Doc:** new section in the apptainer userdocs (separate repo) for
  the `--sandbox` flag.
- **CHANGELOG.md:** new feature, new flags, new build tag, new dep.
- **LICENSE_DEPENDENCIES.md:** both SDK modules (handled in Phase 1).

**Deliverable:** `go build ./...` + `gofumpt` clean;
`make -C builddir check` clean; `scripts/go-test -v ./...` green;
`scripts/e2e-test -v -run TestE2E/SEQ/ACTIONS/sandbox` green;
`scripts/check-go.mod` clean.

### Phase 8 — Hardening (post-PoC, separate scope)

- Metrics: `apptainer sandbox inspect --metrics <sif>` (map
  `sb.Metrics`).
- GPU: investigate vfio / nvidia driver injection into libkrun.
  Requires upstream msb/libkrun work.
- Network: `WithPorts`, `WithNetwork`, `WithProxy` — post-PoC.
- Snapshot/restore: `sb.Snapshot`, `Restore` — not needed for PoC.
- `WithInterceptTLS`, `WithSecrets` — post-PoC.
- Rootful path (new setuid helper) — only if rootless fails on some
  platform.

## Open questions (resolved in Phases 0–3)

1. **`WithRootDisk(Managed)` writable upper over a read-only dir,
   rootless, no in-guest kernel-squashfs, no in-guest FUSE.** Phase 0
   spike is the gating check.
2. **`WithUser` name resolution.** Does msb resolve names against the
   guest passwd, or must we always pass a numeric uid?
3. **`WithImage(dir)` as an overlay lower.** Does it work with a dir we
   extract ourselves, or does it need a fresh image / a prebaked one?
4. **Interactive shell stdio path.** `WithExecTTY(true)` +
   `WithExecStdinPipe()` — does the msb exec stream handle Ctrl-D for a
   clean shell exit, or do we need an explicit `EOF` signal?
5. **`ExecStream` vs. `Attach`.** Which is the right primitive for
   `apptainer shell`? Verify the `Attach` PTY behavior under msb.
6. **CPU/memory observability.** `nproc` and `/proc/meminfo` in-guest
   reflect the vCPU vCount and the `mem` value we passed, right?

## Rollout / sign-off checklist

Per `AGENTS.md`:

- `gofumpt -w .` (not `gofmt`) clean.
- Every new exported function/type has a doc comment.
- `CHANGELOG.md` updated for the new feature, flags, build tag, dep.
- `scripts/update-license-dependencies.sh` run for the new deps.
- `scripts/check-go.mod` passes (Go version pinned in `go.mod`).
- `make -C builddir` clean.
- `make -C builddir check` clean (includes `golangci-lint` +
  `shellcheck` + `markdownlint`).
- `scripts/go-test -v ./...` green (includes `apptainer_engine`,
  `oci_engine`, and the new `sandbox_engine`).
- `scripts/e2e-test -v -run TestE2E/SEQ/ACTIONS/sandbox` green.

## Risks

1. **libkrun on non-Fedora hosts** (Ubuntu is the worst case we've seen)
   may require user-side setup. Mitigate with an admin doc + a
   preflight `EnsureRuntime` that produces a clear error message.
2. **msb/libkrunfw updates** will be required to keep up with upstream;
   pin versions and document a compat matrix in the changelog.
3. **Rootless libkrun on HPC cluster nodes** may hit kernel
   capabilities or cgroup issues. Test early, fail early, error clearly.
4. **`WithImage(dir)` overlay semantics** — we're assuming this works.
   Phase 0 is the gate. If it fails, B falls back to `WithImageDisk`
   with a prebaked ext4 image, which is a bigger lift and needs a new
   plan.
5. **Security surface.** New FFI boundary (Rust msb SDK + libkrun).
   Document the threat model: the guest is trusted, the VM boundary
   is the isolation boundary; apptainer does not own the kernel or
   the guest init. Update `SECURITY.md` on feature release.
6. **`apptainer-engine` build tag interplay.** Confirm that
   `sandbox_engine` can coexist with `apptainer_engine` and
   `oci_engine` in the same build, and that the `starter` binary's
   fixed engine set (which is the set of `go:build` tags in that
   build) does not conflict with a non-setuid launch for sandbox.

## Success criteria (PoC is done when)

- `apptainer shell --sandbox <sif>` works interactively on a fresh Linux
  host (developed and verified on aarch64; x86_64 is supported — no
  `/dev/kvm` required when libkrun has a non-KVM fallback).
- `apptainer run --sandbox <sif>` runs a custom `%runscript` from the
  SIF's data partition with the correct user + env.
- `apptainer run --sandbox --sandbox-mem 512 <sif>` OOMs
  deterministically.
- `apptainer run --sandbox --sandbox-cpus 2 <sif>` reports `nproc = 2`
  in-guest.
- `apptainer run --sandbox <sif> -- --nv` fails cleanly.
- `apptainer run --sandbox <sif> -- --net` fails cleanly.
- `apptainer --sandbox --instance` + `apptainer instance stop` works
  end-to-end.
- No `apptainer` binary in the guest.
- No setuid starter in this code path.
- No root-defaulting; the executing user is always the mirror of the host
  caller, never `uid 0` (there is no `--user` flag — see §Errata).
- E2E suite green on the PoC branch.
- A user with the installed apptainer binary can run a SIF in an
  isolated microVM **without reading any docs**. This is the
  user-visible win.

## Where we are

Phase 0 (spike), Phase 1 (plumbing), Phase 2 (guest rootfs + exec,
in-guest composition), Phase 3 (user/uid handling), Phase 4 (parity +
directory bind mounts), Phase 5 (image and archive bind mounts), and
Phase 6 (lifecycle, IPC, signals — quiet/label/timeout flags, signal
forwarding, instance best-effort plumbing) are complete. The full action
set (run/shell/exec/test) works in the sandbox engine with the SIF content
as the guest's read-only root, a writable upper, the caller's host
identity mirrored (never root, never out of the image), and the caller's
`$HOME` and `-B`/`--bind` (plain directories, SIF data partitions,
standalone squashfs/ext3, and tar archives) shared into the guest.

Next up is **Phase 7** (tests + docs: the `e2e/` suite lives in the `e2e/`
group `ACTIONS/sandbox` and needs sudo / the installed binary / a
microVM-capable host; the `CHANGELOG.md` entry for this feature is in,
`LICENSE_DEPENDENCIES.md` already has the microsandbox Go SDK from Phase 1).
A follow-up item (separate PR, per the Phase 6 "Not done" note) is making
`apptainer instance stop <name>` drive `sb.Stop`/`RemoveSandbox` for
microVM instances, which requires a small backward-compatible extension of
the shared `internal/pkg/instance` API (e.g. a `SandboxName` field and a
per-engine "is alive / stop it" seam, alongside the existing `Pid`-based
one for container instances) — deliberately not part of this sandbox-only
phase.

## Future improvements (Apptainer 2.0, not this PoC)

These are internal improvements to this framework, not part of the
current phases (not a 1.7 deliverable). They do not change the PoC
above; recorded here so the path is documented. The end user sees the
same command, the same SIF, and the same result in every case — only
the internal read path changes (FUSE shim, then kernel mount).

Note on the read model: today the engine reads the SIF's squashfs
partition with `squashfuse` in the guest (and `apk add squashfuse` into
the base image on first use). That satisfies the "run a SIF in a
microVM" deliverable now, but it is the workaround, not the end state.
The end state removes the in-guest FUSE shim entirely.

1. **Both squashfs and erofs partitions (2.0).** Apptainer 2.0 will
   accept SIFs whose rootfs partition is erofs as well as squashfs.
   - **Upstream (libkrun / libkrunfw):** erofs is enabled by default in
     the libkrunfw kernel (squashfs is not), so erofs partitions can be
     mounted natively by the VM.
   - **Interim (Apptainer, before the libkrun feature lands):** the
     engine can be made partition-format-agnostic by swapping the read
     shim — `squashfuse` for squashfs, `erofsfuse` for erofs — reading
     the partition at its SIF offset. Same shape as today; just a second
     FUSE path.
   - This is an engine generalization (detect partition type, pick the
     matching `*fuse` shim), not a change to the rest of the PoC.

2. **Native kernel mount of the SIF partition (2.0, upstream).**
   libkrun could mount the image *at an offset*, letting the VM mount
   the SIF's erofs/squashfs partition directly as a kernel mount — no
   FUSE in the guest at all.
   - **Upstream (libkrun / libkrunfw), not Apptainer:** this is a
     Rust + kernel-config feature in the libkrun/libkrunfw runtime,
     reachable only via a PR contributed there and merged. It is not Go
     code and not something Apptainer implements itself.
   - microsandbox *already* supports erofs + overlayfs, but only for
     mounting OCI layers; this generalizes that path to SIF partitions.
   - When it exists, the engine drops the in-guest FUSE shim and the
     `apk add` and mounts the partition natively (offset mount + erofs
     over the writable upper). Until then we stay on the FUSE path.

Both are "would be nice, and the path is clear" — neither blocks the
current PoC, which is unblocked and has a working path today.

3. **Engine selection + the "sandbox" naming collision (2.0).** The word
   "sandbox" is overloaded: `apptainer build --sandbox` / `pull --sandbox`
   mean *sandbox image format* (a chroot directory), while the new
   `run/exec/shell/test --sandbox` means *microVM engine*. Two consequences
   and their resolution:

   - **Runtime env-var collision (fixed in the PoC).** All three flags
     originally claimed the `SANDBOX` env key. The bare boolean was
     dangerous: `APPTAINER_SANDBOX=1` in the environment silently
     redirected the *action* commands to the microVM engine (a user who
     set it for `build`/`pull` would accidentally opt into a new feature).
     The new action flag's `EnvKeys` is now empty; `--sandbox` is
     flag-only for the PoC. The sub-flag keys (`SANDBOX_CPUS`,
     `SANDBOX_MEM`, `SANDBOX_ROOTDISK`, `SANDBOX_QUIET`, `SANDBOX_LABEL`)
     are unique to this feature and remain valid env keys.
   - **Mental overlap (deferred).** The same flag name meaning two things
     on different commands is the acceptable PoC trade-off; it is
     contextual (which command) and documented. For 2.0, decide the real
     engine/format selector — a config-file setting, a non-boolean env
     (e.g. `APPTAINER_ENGINE=sandbox`), or a distinct flag — once both
     filesystem formats (squashfs/erofs) and both execution engines
     (namespace/microVM) are first-class.

    This is the "naming things is hard" decision to take up at the 2.0
    launch; it is deliberately *not* a PoC deliverable.

---

## Errata

This plan is a point-in-time record of the proof-of-concept evaluation; it
is not the authoritative reference (that belongs in the userdocs and
admindocs repos) and is not long-lived. Some earlier "design" statements
above describe the approach the spike assumed, not what was actually
implemented. The following corrections take precedence over the
contradicting bullets and are the current truth for the feature.

1. **The squashfs read path is in-guest FUSE, not host-side.** The
   original "no in-guest FUSE / host materialises the dir" goal (see §
   Non-goals and the Phase 0/2 sub-tasks) was superseded. The SIF file is
   delivered to the guest over virtiofs and its squashfs partition is read
   in the guest with `squashfuse -o offset=N`. The "Dissolves the
   cumbersome-mounts" and "Deterministic squashfs read" rationale bullets
   still hold in spirit (no dependence on the host kernel squashfs driver
   or `IsUnprivileged()`), but the mechanism is the in-guest FUSE shim,
   which is the current, working path.

2. **There is no `--user` flag, and the user is never chosen out of the
   image.** The engine mirrors the *host* user (host `/etc/passwd` is the
   source of truth), patches the caller's row into the guest's
   `/etc/passwd` / `/etc/group`, and drops to it via the `sandbox-helper`
   (chroot + setgid + setuid + exec). Any statement that the engine
   "selects the SIF's first non-root user" (Phase 0 `WithUser` finding,
   Phase 3 revision note, and the `No root-defaulting` bullet's parenthetical)
   is superseded. There is no `--user` flag. See §Phase 3 (revised).

3. **Privilege drop uses the `sandbox-helper` C binary, not the image's
   `su`/`setpriv`/PAM.** Any "chroot … su &lt;caller&gt;" phrasing (Phase 3,
   the Phase 0 `WithUser` notes) is superseded. The helper is a static
   musl binary installed under `libexec/apptainer/bin`, delivered to the
   guest over virtiofs and copied to the native root disk before exec. It
   exists to make the PoC testable today because the chroot + privilege-drop
   is not yet a *public* microsandbox API function. See
   `SANDBOX_ARCHITECTURE.md`, *Privilege drop — the sandbox-helper*.

4. **The boot base image is a temporary Alpine OCI image.** The plan's
   "No bundled distro / no `WithImage("alpine")`" and "No Docker/OCI
   images" statements referred to the *artifact* (which stays a SIF) and to
   bundling a distro. They do not apply to the *boot base image*, which is
   currently `alpine:3.25` pulled at first use (plus a one-time
   `apk add squashfuse`). This is a proof-of-concept stand-in; the
   long-term direction is an Apptainer-shipped ext4 base image. See
   `SANDBOX_ARCHITECTURE.md`, *The microsandbox library: what it absorbed*.

5. **Architecture is x86_64 *and* aarch64, not "x86_64 only".** The PoC was
   developed and verified on aarch64 (Ubuntu 24.04). Drop any "No ARM /
   x86_64 only for the PoC" reading; the engine is arch-agnostic and Linux-only
   (no Windows/macOS).

6. **Phase 5 and Phase 6 are implemented**, not "pending e2e" in the sense
   of being unfinished: the code for image/archive binds and lifecycle/IPC/
   signals is in-tree and unit-tested; only the live `e2e/` run (which needs
   sudo and a microVM host) remains to be exercised in CI. The "pending e2e"
   markers in those phases mean *the e2e suite run is the open gate*, not that
   the feature is absent.

7. **`apptainer instance stop` is still not wired to the microVM.** Start-only
   instance mode is the deliverable; driving `sb.Stop`/`RemoveSandbox` for a
   microVM instance needs a small backward-compatible extension of the shared
   `internal/pkg/instance` API and is a separate follow-up (Phase 6 "Not done").

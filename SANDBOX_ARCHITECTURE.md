# Apptainer runtime engines — architecture

This document describes the two runtime engines inside Apptainer — the
**container engine** (`apptainer_engine`) and the **sandbox engine**
(`sandbox_engine`) — and explains how they relate to the Apptainer design
objectives.

It also contrasts the two engines with the external arrangements that are
sometimes confused with them: Apptainer running inside a container or a VM
(Lima, a Debian-based Docker image, `podman --runtime crun|krun`). Those are
*platforms to deploy Apptainer on*, not features of Apptainer itself.

Companion to `SANDBOX_PLAN.md`. Where the plan records *how* the sandbox
engine was built, this document records *what it is* and *why it belongs
here*.

---

## The Apptainer execution model

Before comparing the two engines, it is worth stating the contract they both
fulfil. This is what "running a SIF with Apptainer" means to a user, and it
is what the engines must preserve:

- **Same user.** The workload runs as the caller (the host user), not as
  root. The host's `/etc/passwd` is the source of truth.
- **Same working directory.** The shell starts in the caller's cwd, not `/`.
- **Same home.** The caller's `$HOME` is shared with the container by
  default. `--contain` is the opt-out, not the default.
- **Same environment.** `APPTAINER_*` variables, the "Apptainer> " prompt,
  the SIF's `/.singularity.d/actions/*` scripts — all present and
  functional.

This is the explicit contrast with the OCI model. Podman and Docker default
to running as root, starting from `/`, with no shared home. Apptainer's
default is the *least surprise* for a user who is running a script that
expects to be in their home directory as their own user.

```mermaid
graph LR
    subgraph "Apptainer model (both engines)"
        direction TB
        U[Caller: uid 1000, cwd ~/proj, HOME ~/]
        U --> W[Workload: uid 1000, cwd ~/proj, HOME ~/]
    end
    subgraph "OCI model (Podman / Docker)"
        direction TB
        U2[Caller: uid 1000]
        U2 --> W2[Workload: uid 0, cwd /, HOME /root]
    end
```

Both engines preserve the Apptainer model. The difference between them is
*where the boundary is*.

---

## The two engines

### Container engine (`apptainer_engine`)

The container engine is the classic Apptainer runtime. It takes a SIF and
runs it on the **host kernel**, isolating the workload with Linux namespaces
(user, mount, pid, ipc, net, uts) and, in the non setuid path, a user
namespace. There is no second kernel and no virtual machine.

#### Process model — the C starter's four stages

The container engine does **not** run in the `apptainer` CLI process. The
CLI marshals a `config.Common` to JSON, and the **C starter** (the
setuid-capable runtime starter, `cmd/starter`) takes over and drives the
engine through a fixed four-stage lifecycle:

1. **stage1** — resolves privileges, prepares the configuration.
2. **stage2** — the engine's `StartProcess` runs *here*: the SIF's action
   script executes with the host kernel and host mounts in place.
3. **master** — calls `CreateContainer` (mount setup, network setup via
   the RPC server), then `MonitorContainer` (blocks until the container
   exits), then `CleanupContainer` (tears down mounts and namespaces).
4. **rpc-server** — a `net/rpc` server that answers the privileged or
   unprivileged setup calls the other stages cannot make in-process.

These stages map onto the `Operations` interface implemented by the
container engine in `internal/pkg/runtime/engine/apptainer/`:

| `Operations` method | Called from | Responsibility |
| --- | --- | --- |
| `InitConfig` | stage1 | store config, re-parse `apptainer.conf` |
| `PrepareConfig` | stage1 | validate + prepare the container config |
| `CreateContainer` | master | mount setup, network setup |
| `StartProcess` | stage2 | **the container process** |
| `PostStartProcess` | master | post-launch bookkeeping |
| `MonitorContainer` | master | block until the container exits |
| `CleanupContainer` | master | unmount, tear down namespaces |

```mermaid
sequenceDiagram
    participant CLI as apptainer CLI
    participant S1 as stage1
    participant S2 as stage2
    participant M as master
    participant R as rpc-server

    CLI->>S1: config.Common (JSON)
    S1->>S1: InitConfig, PrepareConfig
    S1->>M: fork
    M->>R: fork + Unix socket
    M->>R: CreateContainer (mounts, net)
    M->>S2: fork
    S2->>S2: StartProcess (the SIF action)
    S2-->>M: exit code
    M->>M: MonitorContainer (returns)
    M->>M: CleanupContainer (unmount)
    M-->>CLI: exit code
```

#### Rootfs

The SIF's squashfs rootfs is mounted on the **host**: via the kernel
squashfs driver or via FUSE (`squashfuse`), selected by
`IsUnprivileged()`. The mount lives in the host mount namespace and is
carried into the container's namespace. The SIF's
`/.singularity.d/actions/*` and `/etc/passwd` are read through that host
mount.

#### Identity

The caller is resolved from the host's `/etc/passwd` and the starter sets
the target uid/gid before `StartProcess`. The image's `/etc/passwd` is
read for the shell and gecos, but the *host* identity is authoritative.
Never root by default, never a user selected from the image.

#### Isolation boundary

The boundary is the **Linux namespace + cgroup** boundary, on the host
kernel. No hypervisor, no second kernel. Privilege escalation out of the
container is a host-kernel concern, exactly as for any namespaced workload.

---

### Sandbox engine (`sandbox_engine`)

The sandbox engine takes the **same SIF** and runs it inside a **fresh
microVM**, booted per launch by the microsandbox SDK (libkrun + `msb` +
`libkrunfw`). Each launch is a separate kernel, a separate userspace, a
separate set of devices.

The user-visible surface is the same four actions, gated by a flag:

```text
apptainer run   --sandbox [flags] <sif> [args...]
apptainer exec  --sandbox [flags] <sif> [args...]
apptainer shell --sandbox [flags] <sif>
apptainer test  --sandbox [flags] <sif>
```

plus resource flags (`--sandbox-cpus`, `--sandbox-mem`,
`--sandbox-rootdisk`) and lifecycle flags (`--sandbox-quiet`,
`--sandbox-label`).

#### Build tag

The engine is gated behind the `sandbox_engine` build tag, added to
`GO_TAGS` (non setuid) but **not** to `GO_TAGS_SUID`:

```make
GO_TAGS      := ... oci_engine apptainer_engine fakeroot_engine sandbox_engine
GO_TAGS_SUID := ... apptainer_engine fakeroot_engine
```

The sandbox engine is a **rootless, non setuid** feature. An untagged build
has no microsandbox SDK dependency and returns a clear "rebuild with the
`sandbox_engine` build tag" error.

#### Process model — a single in-process lifecycle

Unlike the container engine, the sandbox engine **does not go through the
C starter** and **does not implement the `Operations` registry**. The C
starter's four stages model a privileged multi-process launch; a microVM
has a single coherent lifecycle — *create, exec, monitor, cleanup* — that
is better modelled in-process from the CLI.

```text
apptainer CLI
  └─ Launcher.Exec
        └─ execSandbox
              └─ sandbox.Exec
                    └─ microsandbox SDK
                          └─ guest: agentd runs the in-guest script
```

```mermaid
sequenceDiagram
    participant CLI as apptainer CLI
    participant E as sandbox.Exec
    participant MSB as microsandbox SDK
    participant G as guest (alpine + agentd)

    CLI->>E: Config
    E->>MSB: EnsureRuntime
    E->>MSB: CreateSandbox(name, mounts, cpus, mem, ...)
    MSB->>G: boot microVM
    E->>MSB: sb.Exec("/bin/sh -c <script>")
    MSB->>G: agentd runs the script
    G->>G: squashfuse, overlay, helper (chroot + setuid + exec)
    G-->>MSB: exit code
    MSB-->>E: exit code
    E->>MSB: Stop, Close, RemoveSandbox
    E-->>CLI: exit code
```

The guest side is a small Alpine base image whose `agentd` runs one shell
script. There is **no `apptainer` binary in the guest**.

#### Rootfs — composed in the guest

The container engine mounts the SIF's squashfs **on the host**. The
sandbox engine delivers the SIF file to the guest and composes the root
**inside the guest**:

1. Bind the SIF read-only into the guest as `/sif.img` (virtiofs).
2. `squashfuse -o offset=N` the image's squashfs partition over that file.
3. `overlay` that read-only dir (lower) with the runtime's writable ext4
   upper (`--sandbox-rootdisk`) to form `/merged`.
4. Patch the caller's row into `/merged/etc/passwd` and `/etc/group`.
5. Bind the caller's host home and any `-B/--bind` entries.
6. Drop to the caller and run the action via the `sandbox-helper`
   privilege-drop binary (below).

The host never mounts the SIF; the host only ships the file. This is what
lets the engine stay rootless and avoid the host `IsUnprivileged()` /
squashfs-driver fragility.

#### Privilege drop — the sandbox-helper

The caller's identity is applied by a small C helper
(`cmd/sandbox-helper/helper.c`, installed as
`libexec/apptainer/bin/sandbox-helper`) rather than by the image's own
`su`/`setpriv`/PAM. It performs the same sequence of syscalls as the
container engine's C starter:

1. `chroot(rootfs)` — enter the merged root.
2. `chdir(workdir)` — the caller's cwd (falling back to the home, then `/`).
3. `setgroups(0, NULL)` — clear supplementary groups.
4. `setgid(gid)` then `setuid(uid)` — drop to the caller.
5. `execvp(command, ...)` — run the action, inheriting the environment the
   engine script exported (`HOME`, `USER`, `PS1`, `APPTAINER_*`).

The helper is a static musl binary, so it needs no runtime from either the
VM base image or the SIF. It is delivered into the guest as a read-only
virtiofs directory bind (`/apptainer-bin/`), then copied onto the VM's
native root disk (`/.apptainer/helper`) before exec — the libkrun kernel
refuses to execute files that live directly on a virtiofs mount.

This removes a real dependency: the SIF image is only required to ship the
command to run (and its shebang interpreter, if it is a script) — never a
working `su`, `setpriv`, shadow file, or PAM stack.

The helper exists to get proof-of-concept testing of the sandbox engine
going. The chroot plus privilege-drop it performs is not yet part of the
microsandbox SDK's *public* API — that capability exists only privately in
microsandbox's Rust code today. So Apptainer carries its own C helper (and
its own small Alpine boot image) to exercise the full flow end to end while
the SDK catches up. The long-term plan is for microsandbox to expose the
privilege drop as a first-class API function; when it does, the engine will
call the SDK directly and the separate helper binary (and its virtiofs
delivery and copy onto the native disk) retires.

```mermaid
graph TB
    subgraph "Host"
        SIF[my.sif]
        HEL[sandbox-helper<br/>libexec/apptainer/bin]
    end
    subgraph "microVM (libkrun)"
        subgraph "base image (alpine)"
            SF[squashfuse -o offset=N]
            OVL[overlay: lower=squash, upper=ext4]
            HB[cp to /.apptainer/helper]
            HP[helper: chroot + setgid + setuid + exec]
        end
        SIF -->|virtiofs| SF
        SF --> OVL
        OVL --> HB
        HEL -->|virtiofs| HB
        HB --> HP
    end
```

#### Identity

Same model as the container engine, implemented differently. The caller is
resolved from the host `/etc/passwd` (`CallerFromHost`), and the engine
*patches* that row into the guest's `/etc/passwd` and `/etc/group`
(replace-or-append) before dropping to it via the sandbox-helper. Host
identity wins. No `--user` flag, no SIF-side user selection, no
root-defaulting.

#### Binds

The full Apptainer bind matrix is classified on the host and materialised
in the guest:

- **plain directory** — virtiofs bind, then `mount --bind` into the merged
  root.
- **`image-src`** (SIF data partition, standalone squashfs, or ext3 file)
  — virtiofs file bind, FUSE-mounted in the guest (`squashfuse` /
  `fuse2fs`), then sub-path bind-mounted.
- **`archive-src`** (tar archive) — virtiofs file bind, FUSE-mounted with
  an archiver, then bind-mounted.

The caller's host home is shared by default unless `--contain`/`--nohome`
is set. Same contract as the container engine.

#### Isolation boundary

The boundary is the **virtual machine**. Separate kernel, separate `/dev`,
a hypervisor boundary (libkrun) between the workload and the host. This
does not depend on the host kernel's namespace behaviour.

---

## The two engines at a glance

| Dimension | **Container engine** | **Sandbox engine** |
| --- | --- | --- |
| Boots a VM? | no | yes, per launch |
| Kernel the SIF runs in | the host kernel | a separate microVM kernel |
| Isolation boundary | namespaces + cgroups | the VM (libkrun) |
| CLI entry | unqualified `run/exec/shell/test` | same, with `--sandbox` |
| Lifecycle owner | C starter, four stages | CLI, in-process |
| `Operations` registry? | yes | **no** (deliberate) |
| SIF rootfs | host mount into container | in-guest: squashfuse + overlay |
| Writable root | host overlay / SIF layer | `--sandbox-rootdisk` ext4 |
| Apptainer in guest? | n/a (no guest) | **no** — shell + squashfuse only |
| Identity | host user (starter target uid) | host user, patched into guest |
| Binds | host bind mounts | virtiofs + in-guest FUSE |
| Setuid? | optional | no (rootless only) |
| GPU / network | supported | not yet (clean errors) |
| Boot cost | ~1 s | ~2 s |

They share the same CLI, the same SIF, and the same identity model. They
differ in **where the boundary is**: a namespace on the host kernel, or a
VM.

### The established model, and the new one

The container engine sits in the **established model** — the one the whole
container ecosystem (Podman, Docker Engine) is built on, and the one
Apptainer itself has always been about: a host runs **super-processes**,
each a container with its own set of namespaces, sharing the host kernel.
The unit of deployment is a container, and the host that runs it can be
local or a **remote** host — an HPC node reached over **Slurm**, a server
reached over **SSH**, a node in a data centre. The boundary is the
namespace; the cost is the namespace; the model is fast, full-featured, and
the one Apptainer has always offered.

But the Apptainer model is even simpler than "run a container." At its
heart it is **just executing the SIF** — the `run-singularity` model:
`apptainer run app.sif`, or over SSH/Slurm,
`srun --pty apptainer run app.sif` / `ssh node 'apptainer run app.sif'`.
The user does not think about a container, a runtime, or an engine. They
think about "run my image here." That is the established model, and it is
still there, unchanged, for every workload a user trusts — their own code,
their site's code, a well-known release. It remains the default.

The sandbox engine is the **new feature**, for when the namespace boundary
is not strong enough. Instead of a super-process in a namespace, the
workload is a guest in a **separate kernel**. The boundary is the VM; the
model is per-task (start a fresh VM, tear it down when done). This is the
option for a workload you do **not** trust — third-party images, unvetted
content, adversarial input — where the user wants the kernel boundary and
is willing to pay the extra boot for it.

So the position is: **the established "just execute the SIF" model remains
the default and covers the vast majority of use; the sandbox engine is a
new, opt-in feature for the untrusted-workload cases where a stronger
boundary is needed.** Apptainer does not replace one with the other — the
same `apptainer run app.sif` is trusted by default, and the same command
with `--sandbox` is isolated. The user picks the boundary per workload, not
per toolchain.

### A concrete operational difference: explicit resources

One practical consequence of the VM boundary is worth naming, because it is
the kind of thing that surprises people coming from the established model.

In the established (shared-kernel) model the workload **shares the host's
kernel and the host's writable filesystem**. It inherits the host's memory
and disk. A runscript that needs 8 GiB gets 8 GiB; a scratch dir that needs
40 GiB gets 40 GiB. There is nothing to configure, and there is no OOM or
"no space left on device" that the user has to pre-empt — the host has it.

In the sandbox model the VM is a **separately sized resource**, so the
user must declare its size or risk hitting a wall the host does not have:

- `--sandbox-mem <MB>` — the VM's memory reservation (default 1 GiB). A
  runscript that needs more will OOM at that ceiling, not at the host's
  limit.
- `--sandbox-rootdisk <MB>` — the VM's writable root disk (default 2 GiB).
  A runscript that writes more than that fills the VM's disk, not the host's.

This is the old "developer VM" problem returning: in the days when people
ran their work inside a dedicated VM they had to size it, and it was a
practical nuisance — pick the wrong number and the workload OOMs or runs
out of space, in a way that "just run it on the host" never did. The
sandbox engine has the same property, **by design**: a real, sized, isolated
resource is what makes the boundary strong. The defaults (1 GiB / 2 GiB)
are set above the historical 512 MiB OOM cliff for real runscripts, and the
flags make the allocation explicit rather than an afterthought. For the
trusted, shared-kernel default, none of this is a concern at all.

File sharing was the other historical nuisance that made the VM model
unusable. In the established model the container **shares the host's
filesystem**: the SIF, the caller's `$HOME`, and the `-B`/`--bind` mounts
are all host paths, visible at the same path, with host filesystem speed.
In the old "developer VM" model, getting files in and out of the VM was a
chore — `scp` them across, set up a 9p share, accept the cross-filesystem
latency, or give up. That friction, combined with the cold boot time, is
why a per-task VM was unthinkable.

Both of those are gone in the microVM model, and that is what makes
"start a fresh VM per task" a real option rather than a theoretical one.
The microsandbox SDK delivers the SIF file and the host directories into
the guest over **virtiofs** — the same path the established model uses for
shared files, but across the VM boundary. The result is that:

- **Boot time** is on the order of a second (the microVM), not minutes (a
  full VM), so a per-task VM is affordable.
- **File access** is virtiofs-backed, so the SIF and the caller's home are
  shared with the guest at the same path, with acceptable access time — the
  "sharing files across the VM" chore is gone.

So the two things that historically made the VM model unusable — cold boot
and file sharing — are both addressed by the microVM + virtiofs
combination. What remains (explicit resource sizing) is a deliberate
consequence of the boundary being a real, isolated resource.

---

## The legacy model: `apptainer-suid`

For contrast, it is worth naming the model that preceded the user-namespace
one, even though it is not part of the comparison above.

The original Apptainer (and Singularity before it) ran containers through a
**setuid root starter**. The `apptainer` CLI was a thin wrapper; the real
work was done by a setuid-root `starter` binary that:

1. dropped into a real root context,
2. performed the privileged setup (mounts, namespaces, device nodes) as
   actual root,
3. dropped to the target uid,
4. exec'd the container process.

The C starter's four stages (stage1 / stage2 / master / rpc-server) and the
`Operations` interface described in the container-engine section above are the
direct descendants of that model. The setuid path and the user-namespace path
share the same engine and the same starter; the difference is whether
stage1 has a real saved root uid to escalate into.

### Why it exists, and why it is being retired

The setuid starter was the only way to get a real root context without a VM,
on kernels or in configurations where user namespaces are unavailable or
restricted. It remains the most privileged, and therefore the most
security-sensitive, path in the tree: the starter can run as a setuid binary,
and AGENTS.md explicitly warns that modifying the C starter requires
understanding the security implications of a setuid binary.

Two things make it a candidate for deprecation:

- **Maintenance cost.** The setuid starter is C, it is the security-critical
  core of the tree, and it is the surface that has the most to lose from a
  bug. Keeping it current — and audited — is a standing cost.
- **User namespaces are now the default.** On the platforms Apptainer most
  lives on, the user-namespace flow (the container engine without setuid)
  is the supported path. The setuid path is a fallback for the cases where
  user namespaces are unavailable.

The sandbox engine is relevant here because it is the first new engine in the
tree that is **rootless-only** by construction: it is added to `GO_TAGS` but
not to `GO_TAGS_SUID`. It has no setuid starter in its path. If the setuid
starter is eventually retired, the two remaining engines — the container
engine (user namespace) and the sandbox engine (microVM) — both stand on
rootless ground. The setuid starter is the one piece of the legacy model that
the two current engines do not depend on.

> **Note:** `oci_engine` (the in-tree OCI runtime) is not part of this
> comparison. It is a separate engine for running OCI images and is not
> relevant to the SIF container-vs-sandbox question.

---

## Why a sandbox engine belongs in Apptainer

### The maintainer's question

> "I don't see how Micro VMs could fit into the Apptainer design
> objectives. It already does not attempt to emulate a whole operating
> system, let alone provide a separate kernel. That sounds to me like a
> totally separate tool."

The answer has three parts.

**1. It is not a separate tool; it is a second isolation boundary for the
same artifact.**

Apptainer's design objective is not "run a SIF." It is "run a SIF as the
caller, in the caller's context, with the caller's expectations." The
container engine does that with a namespace boundary. The sandbox engine
does the *same thing* — same SIF, same caller, same home, same cwd, same
prompt — with a VM boundary. The user's contract is unchanged. The only
thing that changes is the strength of the isolation boundary, which is
exactly the kind of thing Apptainer has always offered (unprivileged vs
setuid).

**2. It is not emulating an operating system.**

The sandbox engine does not run systemd, does not install packages into a
running guest, and does not provide a general-purpose OS. The "guest" is a
minimal boot image — currently an Alpine base (a proof-of-concept stand-in;
see *The microsandbox library* for the long-term direction of an
Apptainer-shipped ext4) — whose only job is to run one shell script:
squashfuse the SIF partition, overlay it, chroot, drop to the caller via
the `sandbox-helper`, and exec the action. That is the same amount of "OS"
as the container engine's stage2 (chroot into the SIF root, drop to the
caller, exec the action). The difference is that the chroot is in a
separate kernel instead of the host kernel.

**3. The integration cost is minimal because the heavy lifting is
external.**

The microsandbox project (Go SDK + libkrun + `msb` + `libkrunfw`) owns the
VMM, the guest agent, the kernel, and the FFI boundary. Apptainer's
contribution is a single Go package
(`pkg/runtime/engine/sandbox/`) that calls a Go API. There is no Rust, no
VMM, no kernel config, no distro packaging in this tree. The build tag
keeps the dependency out of untagged builds. This is the same shape as
every other engine in the tree: a `Config` struct, an `Exec` entry point,
and a set of build-tag-gated files.

### The user's question

> "I'm basically trying to put an extra isolation layer behind Apptainer
> rather than switch to Podman."

That is exactly what `--sandbox` is. You keep your SIFs, your scripts,
your `apptainer run ~/app.sif` habit, your home directory, your user, your
cwd. The only difference is that the boundary around your workload is a
VM instead of a namespace.

If you were to do the same thing with Podman today, the options are:

- `podman --runtime crun` — a container (runc-equivalent). Same namespace
  boundary as the Apptainer container engine.
- `podman --runtime krun` — a microVM. Same VM boundary as the Apptainer
  sandbox engine. But the artifact is an OCI image, not a SIF. The
  identity is root-in-the-guest by default. The home is not shared. The
  cwd is `/`.

The Apptainer sandbox engine gives you the microVM boundary *without
leaving the SIF ecosystem*. That is the point.

```mermaid
graph LR
    subgraph "SIF ecosystem (Apptainer)"
        A1[apptainer run app.sif] --> C1[container engine<br/>namespace boundary]
        A2[apptainer run --sandbox app.sif] --> C2[sandbox engine<br/>VM boundary]
    end
    subgraph "OCI ecosystem (Podman)"
        B1[podman --runtime crun run img] --> D1[container<br/>namespace boundary]
        B2[podman --runtime krun run img] --> D2[microVM<br/>VM boundary]
    end
    C1 -.->|same boundary| D1
    C2 -.->|same boundary| D2
```

The symmetry is clean: `crun`/`krun` are the two backends Podman offers;
`apptainer_engine`/`sandbox_engine` are the two backends Apptainer offers.
The user's artifact (SIF vs OCI) and their identity expectations (Apptainer
vs OCI) determine which column they stand in.

### Why there is no OCI-SIF bridge (and why that matters)

Apptainer made the decision to stay with the SIF format and leave OCI
execution to the Podman project. There is no OCI-SIF bridge (as there was
in SingularityCE 4.0), and there is no OCI runtime in Apptainer. This is a
deliberate scoping decision, not a gap.

The consequence: a SIF user who wants a microVM boundary has *no* path to
one through the OCI ecosystem. They would have to convert their SIF to an
OCI image, re-express their identity expectations (root, `/`, no shared
home), and adopt a different toolchain. The sandbox engine removes that
cost. The user keeps their SIFs and their scripts; they add one flag.

### The performance question

The overhead of the isolation mechanism itself scales by orders of
magnitude:

| Isolation boundary | Theoretical overhead (magnitude) |
| --- | --- |
| User namespace (container engine) | ~10 ms |
| MicroVM (sandbox engine, libkrun) | ~100 ms |
| Full VM (QEMU, Lima, Docker Machine) | ~10 s+ (cold) |

The microVM is one order of magnitude slower than the namespace, but
**two orders of magnitude faster** than a full VM. That is the key
point: the sandbox engine sits in the gap between "no real boundary" and
"a full machine you have to start."

That two-order-of-magnitude gap is exactly what makes a *per-task* VM
thinkable. A full VM boot (QEMU, Lima, Docker Machine) is on the order of
minutes cold, tens of seconds warm, so a persistent VM is the only sane
model — you start it once and amortise the boot across many runs. A
microVM boot is on the order of a second, so a *fresh, torn-down-after-use*
VM per task is affordable. The sandbox engine therefore offers a VM
boundary with the same per-run ergonomics as a container: the VM is a
detail, not a platform the user has to start and keep alive. The
"amortised (VM already up)" trade-off in the outside table is the
persistent-VM model; the sandbox engine does not have to make that
trade-off at all.

The microsandbox project is what made that gap close: it provides a Go SDK
that manages the VMM lifecycle, the guest agent, and the virtiofs file
delivery, so the Apptainer engine is a thin orchestration layer rather than
a VMM integration.

### The microsandbox library: what it absorbed

Earlier attempts at a Lane B equivalent involved interfacing directly with
libkrun, which surfaced all the complexity the maintainer's question
assumed Apptainer would have to carry: Rust FFI, kernel config, guest
agent protocol, disk image management. The microsandbox project absorbed
that. Apptainer calls a Go API:

```go
msb.EnsureRuntime(ctx, ...)
sb, _ := msb.CreateSandbox(ctx, name,
    msb.WithImage(baseImage),
    msb.WithRootDisk(msb.RootDisk.Flat(...)),
    msb.WithMounts(mounts),
    msb.WithMemory(1024),
    msb.WithCPUs(1),
)
out, _ := sb.Exec(ctx, "/bin/sh", []string{"-c", script})
sb.Stop(ctx)
sb.Close()
msb.RemoveSandbox(ctx, name)
```

That is the entire Apptainer-side integration. No VMM code, no Rust, no
kernel, no distro. The `sandbox_engine` build tag gates it behind the
non setuid build. An untagged build has zero dependency on the SDK.

Two parts of the current setup are proof-of-concept, chosen so the engine
can be tested end to end today rather than kept as permanent Apptainer-side
machinery. First, the **Alpine base image** (`alpine:3.25` OCI reference,
plus the one-time `apk add squashfuse` when the image lacks it) is a
stand-in boot root: it supplies the shell and the in-guest
overlay/squashfuse tooling. Second, the **managed ext4 root disk**
(`WithRootDisk(Flat)` / `--sandbox-rootdisk`) is the writable upper. The
long-term direction is for Apptainer to **ship its own small ext4 image**
(the writable root and the few guest-side tools it needs), built and
versioned by Apptainer, rather than pull a distro image at first use. That
removes the OCI pull, the `apk` dependency, and the `NetworkPublic`
first-use path from the critical path, and leaves microsandbox to provide
only the VMM, kernel, agent, and the chroot + privilege-drop (today the
out-of-tree `sandbox-helper`).

Neither part is a blocker. They are *good enough* for the sandbox engine to
be a usable, testable feature now. When the engine goes into production,
more options will likely be available from microsandbox and a richer set of
production-grade boot images — but the current combination already delivers
the full flow, which is the point of the proof of concept.

### The erofs convergence

A note on formats: the microsandbox project is converging from OCI-layer
images to **erofs** partitions (which are enabled by default in the
libkrunfw kernel). Apptainer 2.0 is planning to accept erofs SIF rootfs
partitions alongside squashfs. The two formats are converging, which
reduces the FUSE-shim surface in the sandbox engine (erofs can be mounted
natively by the VM kernel; squashfs still needs the in-guest FUSE path
until libkrun adds offset-mount support).

---

## The "outside": platforms to deploy Apptainer on

The following are **not** engines. They are arrangements where Apptainer
itself is deployed inside a container or a VM, and the *guest's* Apptainer
(the container engine, running inside the guest) is what runs the SIF.

They remain valid options. The sandbox engine does not replace them; it
adds a different capability (per-launch microVM from the host, no
persistent guest Apptainer).

### Apptainer in a container (Docker image, Podman)

The `dist/docker/Dockerfile` builds Apptainer from source into a
`FROM scratch` image (Debian bookworm base). The resulting image can be
run with `docker run` or `podman run`, with `--runtime crun` (container)
or `--runtime krun` (microVM). In all cases, the *guest* Apptainer is the
container engine. The host's kernel or the microVM's kernel runs the SIF.

This is the same shape as the Lima template below, with a different base
OS and a different transport.

### Apptainer in a Lima VM (`template:apptainer`)

The Lima template is a declarative file that:

- boots an Ubuntu LTS cloud image as a persistent VM,
- installs Apptainer from the official PPA (`ppa:apptainer/ppa`),
- shares the host's `$HOME` into the guest (via `_default/mounts`),
- sets `APPTAINER_TMPDIR=/var/tmp` (because Ubuntu 24.10+ moved `/tmp`
  to tmpfs, which breaks Apptainer builds).

The `apptainer.lima` wrapper script checks that the instance is running,
prepends `$HOME` to `APPTAINER_BINDPATH`, and execs the guest Apptainer.
The user's command is indistinguishable from native Apptainer.

### How the "outside" differs from the sandbox engine

| | **Sandbox engine** (in-tree) | **Lima / Docker image** (outside) |
| --- | --- | --- |
| Who owns the VM | the `apptainer` binary, per launch | the user (persistent) |
| Apptainer in the guest? | **no** | **yes** (PPA or Docker image) |
| VM lifetime | one per action, torn down | long-lived, `limactl start/stop` |
| Engine running SIF | none (no Apptainer in guest) | guest's container engine |
| Boot cost per run | ~2 s | amortised (VM already up) |
| Dependency | microsandbox SDK + libkrunfw | Lima + guest OS + apptainer |
| User must know about | nothing (a flag) | the VM, the guest, the transport |

The sandbox engine is "Apptainer is the host citizen; the VM is a detail."
The Lima / Docker arrangements are "Apptainer is the guest citizen; the VM
is the platform."

Both are valid. The sandbox engine adds a capability that the "outside"
arrangements do not have: per-launch microVM isolation from the host, with
no persistent guest Apptainer to maintain, and no `limactl` / `docker`
knowledge required.

---

## Security framing

Per `SECURITY.md`, the threat model is the same in all cases: **users trust
the images they run; the risk is privilege escalation out of the chosen
boundary, not the content.**

- **Container engine**: the boundary is the host kernel (namespaces +
  cgroups). Escalation is a host-kernel concern.
- **Sandbox engine**: the boundary is the VM. The guest is trusted; the
  VM boundary is the isolation boundary. Apptainer does not own the guest
  kernel or guest init — `msb`/`libkrunfw` do. The new surface is a Go API
  (the microsandbox SDK) plus the hypervisor.
- **Outside (Lima / Docker)**: the boundary is the VM the user started.
  Apptainer inside it is a guest citizen; its own threat model applies
  *within* the VM.

---

## Summary

- The **container engine** is the classic Apptainer: a SIF on the host
  kernel, driven by the C starter's four stages, namespace isolation.
- The **sandbox engine** is the new native feature: the same SIF, but in a
  per-launch microVM, driven in-process, rootfs composed in the guest,
  host identity patched in, no Apptainer in the guest. Stronger isolation,
  ~2× the boot cost.
- Both engines preserve the Apptainer execution model: same user, same
  cwd, same home, same action scripts. They differ only in the boundary.
- The **outside** arrangements (Lima, Docker image, `podman --runtime
  krun`) are platforms to deploy Apptainer on. They remain valid. The
  sandbox engine adds a capability they do not have: per-launch microVM
  from the host, with no guest Apptainer to maintain.
- The integration cost is minimal: one Go package, one build tag, one Go
  SDK dependency (gated). No VMM, no Rust, no kernel, no distro in this
  tree.

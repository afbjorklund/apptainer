// Copyright (c) Contributors to the Apptainer project, established as
//   Apptainer a Series of LF Projects LLC.
//   For website terms of use, trademark policy, privacy policy and other
//   project policies see https://lfprojects.org/policies
// Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
// This software is licensed under a 3-clause BSD license. Please consult the
// LICENSE.md file distributed with the sources of this project regarding your
// rights to use or distribute this software.

//go:build sandbox_engine

package sandbox

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
	"github.com/apptainer/apptainer/pkg/sylog"
	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/term"
)

// execTimeout bounds the in-guest action so a wedged guest cannot hang the
// host. It is applied to the exec handshake and as the guest-side kill.
const execTimeout = 10 * time.Minute

// sandboxNameRoot is the leading token of the microsandbox name; a monotonic
// suffix is appended at launch time to keep names unique across runs.
const sandboxNameRoot = "apptainer-sandbox"

// hostHomeGuestPath is the guest path the caller's host home is virtiofs-bound
// to before being bind-mounted into the merged root.
const hostHomeGuestPath = "/host-home"

// Exec launches a SIF image inside a microsandbox and runs the requested
// action as the caller (the host's current user), returning the guest exit
// code.
//
// apptainer's identity model: the host's /etc/passwd is the source of truth.
// The caller is always known (resolved if the launcher did not set it) — the
// engine never selects a user out of the image and never defaults to root. It
// patches the caller's row into the guest's /etc/passwd and /etc/group and su's
// to it.
//
// The guest root is composed entirely inside the microVM (no host-side re-pack):
//
//  1. Bind the SIF (read-only) into the guest as /sif.img (virtiofs).
//  2. squashfuse the image's squashfs partition over that file (offset N).
//  3. overlay that dir (lower, read-only) with the runtime's writable ext4
//     upper.
//  4. Patch the caller's /etc/passwd + /etc/group rows, and bind the caller's
//     host home, into the merged root.
//  5. chroot into the merged root and su to the caller's login shell (shell)
//     or the action script (run/exec/test).
//
// Interactive (`shell`) sessions put the host terminal in raw mode and stream
// stdin/stdout/stderr in real time; the non-interactive path collects output.
//
//nolint:funlen // the launch is a linear sequence of distinct steps
func Exec(ctx context.Context, cfg *config.Config) (int, error) {
	caller := cfg.Caller
	if caller == nil {
		u, err := CallerFromHost()
		if err != nil {
			return 1, fmt.Errorf("while resolving the calling user: %w", err)
		}
		caller = u
	}

	offset, err := resolveSquashfsOffset(cfg.Image)
	if err != nil {
		return 1, err
	}

	baseImage := cfg.BaseImage
	if baseImage == "" {
		baseImage = config.DefaultBaseImage
	}
	upperMiB := cfg.UpperMiB
	if upperMiB == 0 {
		upperMiB = config.FlatRootMinMiB
	}
	memMiB := cfg.MemMiB
	if memMiB == 0 {
		memMiB = config.DefaultMemMiB
	}
	cpus := clampCPUs(cfg.CPUs, config.DefaultCPUs)

	labels := map[string]string{"apptainer.image": shortName(cfg.Image)}
	for k, v := range cfg.Labels {
		labels[k] = v
	}

	name := sandboxNameRoot + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)

	// The initial working directory is the host cwd when the guest has it
	// (after bind mounts); the in-guest script falls back to the caller's
	// home, then "/", matching the container engine.
	cwd, _ := os.Getwd()

	// Directory binds: the caller's host home (apptainer's model, shared
	// unless --contain / --nohome) plus any -B/--bind entries. Each is
	// virtiofs-bound into the guest and bind-mounted into the merged root by
	// the in-guest script. The Owner pin fixes the default "present as
	// uid:gid 0:0" behavior so the caller (uid N) can actually read and
	// write its own bind contents; RO is a per-bind attribute.
	owner := &msb.MountOwner{
		UID: caller.UID,
		GID: caller.GID,
	}
	var binds []bindMount
	mounts := map[string]msb.MountConfig{
		"/sif.img": msb.Mount.Bind(cfg.Image, msb.MountOptions{Readonly: true}),
	}
	shareHome := !cfg.NoHome && !cfg.Contain
	if shareHome {
		if home := caller.Dir; home != "" && home != "/" && isDir(home) {
			binds = append(binds, bindMount{Src: hostHomeGuestPath, Dst: home})
			mounts[hostHomeGuestPath] = msb.Mount.Bind(home, msb.MountOptions{
				Readonly: false,
				Owner:    owner,
			})
		}
	}
	// -B/--bind: plain dir binds use the virtiofs dir; image-src / archive-src
	// binds virtiofs-bind the host file (the engine FUSE-mounts it in-guest
	// over a deterministic mountpoint).
	for i, b := range cfg.Bindings {
		src := fmt.Sprintf("/host-bind-%d", i)
		binds = append(binds, bindMount{
			IsFileBind: b.Fstype != "",
			Src:        src,
			Dst:        b.Dst,
			RO:         b.Readonly,
			FSType:     b.Fstype,
			Offset:     b.Offset,
			SubPath:    b.SubPath,
		})
		mounts[src] = msb.Mount.Bind(b.Src, msb.MountOptions{
			Readonly: b.Readonly,
			Owner:    owner,
		})
	}

	script := buildEngineScript(engineScriptParams{
		Caller:  caller,
		Action:  cfg.Command,
		Offset:  offset,
		Binds:   binds,
		Cwd:     cwd,
		Contain: cfg.Contain,
	})

	// execOpts that are safe in both the streaming (TTY) and blocking
	// (non-TTY) paths. TTY + stdin pipe are added only on the streaming path
	// (the blocking sb.Exec rejects a stdin pipe, see exec.go).
	execOpts := []msb.ExecOption{
		msb.WithExecTimeout(execTimeout),
	}
	streamOpts := []msb.ExecOption{
		msb.WithExecTimeout(execTimeout),
		msb.WithExecTTY(true),
		msb.WithExecStdinPipe(),
	}

	sandboxOpts := []msb.SandboxOption{
		msb.WithImage(baseImage),
		msb.WithRootDisk(msb.RootDisk.Flat(msb.RootDiskFlatOptions{
			SizeMiB: uint32(upperMiB), //nolint:gosec // upperMiB is a configured resource
		})),
		msb.WithMounts(mounts),
		//nolint:gosec
		msb.WithMemory(uint32(memMiB)),
		//nolint:gosec // cpus is clamped to 1..255 by clampCPUs
		msb.WithCPUs(uint8(cpus)),
		msb.WithLabels(labels),
	}
	if cfg.NetworkPublic {
		sandboxOpts = append(sandboxOpts,
			msb.WithNetwork(msb.NetworkPolicy.FromProfiles(msb.NetworkProfilePublic)))
	}
	if cfg.Quiet {
		sandboxOpts = append(sandboxOpts, msb.WithQuietLogs())
	}

	if _, err := msb.EnsureRuntime(ctx, msb.RuntimeConfig{}, msb.InstallOptions{}); err != nil {
		return 1, fmt.Errorf("while ensuring the microsandbox runtime is available: %w", err)
	}

	sb, err := msb.CreateSandbox(ctx, name, sandboxOpts...)
	if err != nil {
		// Best-effort cleanup of a half-created sandbox; no in-flight context.
		_ = msb.RemoveSandbox(context.Background(), name) //nolint:contextcheck
		return 1, fmt.Errorf("while creating the microsandbox: %w", err)
	}
	defer teardownSandbox(name, sb)

	sylog.Debugf("launching sandbox %q: base=%s image=%s offset=%d cpus=%d mem=%dMiB upper=%dMiB caller=%d:%d(%s)",
		name, baseImage, cfg.Image, offset, cpus, memMiB, upperMiB,
		caller.UID, caller.GID, caller.Name)

	execCtx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()

	// Match the container engine: when the host is on a terminal, give the
	// action a TTY + stdin and stream in real time (this is what keeps the
	// default `run` shell, and `exec`, alive on a TTY). Otherwise collect
	// output (blocking). This is action-agnostic, exactly like the host
	// engine's TTY handling (which attaches the TTY to the whole thing).
	if onTTY() {
		return runInteractive(execCtx, sb, script, streamOpts)
	}

	// Non-interactive (piped / captured): collect output and the exit code.
	out, execErr := sb.Exec(execCtx, "/bin/sh", []string{"-c", script}, execOpts...)
	if execErr != nil {
		return 1, fmt.Errorf("while running in the microsandbox: %w", execErr)
	}
	writeGuest(os.Stderr, out.Stderr())
	writeGuest(os.Stdout, out.Stdout())
	return out.ExitCode(), nil
}

// onTTY reports whether the host's standard input and output are both
// terminals, the condition under which the engine is interactive. Mirrors the
// container engine's TTY decision (it does not special-case `shell`).
func onTTY() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// runInteractive starts an interactive shell in the guest. When stdin/stdout
// are both a TTY it puts the host terminal in raw mode (so keystrokes and
// Ctrl-C/D are forwarded to the guest PTY rather than handled locally) and
// streams the guest's stdout/stderr in real time while forwarding host stdin.
// Otherwise it falls back to a blocking exec so piped invocations still work.
//
//nolint:maintidx
func runInteractive(ctx context.Context, sb *msb.Sandbox, script string, execOpts []msb.ExecOption) (int, error) {
	stdinFd := int(os.Stdin.Fd())
	stdoutFd := int(os.Stdout.Fd())
	if !term.IsTerminal(stdinFd) || !term.IsTerminal(stdoutFd) {
		return runBlocking(ctx, sb, script, execOpts)
	}

	oldState, err := term.MakeRaw(stdinFd)
	if err != nil {
		sylog.Debugf("cannot enable raw mode, using blocking exec: %v", err)
		return runBlocking(ctx, sb, script, execOpts)
	}
	defer func() { _ = term.Restore(stdinFd, oldState) }()

	handle, err := sb.ExecStream(ctx, "/bin/sh", []string{"-c", script}, execOpts...)
	if err != nil {
		return 1, fmt.Errorf("while starting the shell in the microsandbox: %w", err)
	}
	defer func() { _ = handle.Close() }()

	sink := handle.TakeStdin()
	go pumpStdin(sink)

	exitCode, gotExit := streamGuest(ctx, handle)
	if !gotExit {
		exitCode = 1
	}
	return exitCode, nil
}

// runBlocking runs the in-guest command with collected (non-streaming) output,
// used when the session is not on a TTY.
func runBlocking(ctx context.Context, sb *msb.Sandbox, script string, execOpts []msb.ExecOption) (int, error) {
	out, execErr := sb.Exec(ctx, "/bin/sh", []string{"-c", script}, execOpts...)
	if execErr != nil {
		return 1, fmt.Errorf("while starting the shell in the microsandbox: %w", execErr)
	}
	writeGuest(os.Stderr, out.Stderr())
	writeGuest(os.Stdout, out.Stdout())
	return out.ExitCode(), nil
}

// pumpStdin copies host stdin to the guest until EOF or write error. A nil
// sink (no stdin pipe) simply closes.
func pumpStdin(sink *msb.ExecSink) {
	if sink == nil {
		return
	}
	buf := make([]byte, 8192)
	for {
		n, rerr := os.Stdin.Read(buf)
		if n > 0 {
			if _, werr := sink.Write(buf[:n]); werr != nil {
				break
			}
		}
		if rerr != nil {
			break
		}
	}
	_ = sink.Close()
}

// streamGuest pumps one exec session, writing stdout/stderr to the host in
// real time, until the session terminates. It returns the guest exit code and
// whether a terminal Exited/Failed event was observed.
func streamGuest(ctx context.Context, handle *msb.ExecHandle) (int, bool) {
	exitCode := 0
	gotExit := false
	for {
		ev, err := handle.Recv(ctx)
		if err != nil {
			break
		}
		switch ev.Kind {
		case msb.ExecEventStdout:
			_, _ = os.Stdout.Write(ev.Data)
		case msb.ExecEventStderr:
			_, _ = os.Stderr.Write(ev.Data)
		case msb.ExecEventExited:
			exitCode = ev.ExitCode
			gotExit = true
		case msb.ExecEventFailed:
			if !gotExit {
				exitCode = 127
				gotExit = true
			}
			if ev.Failure != nil {
				_, _ = os.Stderr.WriteString("microsandbox: " + ev.Failure.Message + "\n")
			}
		case msb.ExecEventStarted, msb.ExecEventStdinError:
			// informational; nothing to forward
		case msb.ExecEventDone:
			return exitCode, gotExit
		}
	}
	return exitCode, gotExit
}

// teardownSandbox stops, closes, and removes the sandbox. Stop drains any
// running processes; Close releases the handle; RemoveSandbox deletes the
// on-disk resources. Uses a background context and a 30 s timeout so the
// cleanup path never blocks on an already-canceled caller context; errors are
// best-effort (a wedged guest should not prevent the host from exiting with
// the correct exit code).
//
//nolint:contextcheck // deliberate use of context.Background for cleanup
func teardownSandbox(name string, sb *msb.Sandbox) {
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sb.Stop(stopCtx); err != nil {
		sylog.Debugf("sandbox %q stop: %v", name, err)
	}
	if err := sb.Close(); err != nil {
		sylog.Debugf("sandbox %q close: %v", name, err)
	}
	if err := msb.RemoveSandbox(stopCtx, name); err != nil {
		sylog.Debugf("sandbox %q remove: %v", name, err)
	}
}

// writeGuest copies a captured guest stream to the host stdout/stderr,
// preserving existing newlines (no extra newline is added when the chunk
// already ends in one).
func writeGuest(w *os.File, data string) {
	if data == "" {
		return
	}
	if !strings.HasSuffix(data, "\n") {
		data += "\n"
	}
	_, _ = w.WriteString(data)
}

// clampCPUs coerces the requested vCPU count into the 1..255 range that the
// WithCPUs option accepts, falling back to def when the request is invalid.
func clampCPUs(n, def int) int {
	if n < 1 || n > 255 {
		return def
	}
	return n
}

// shortName returns the base name of a path, or the path itself if it has no
// directory component, for use as a label value.
func shortName(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}

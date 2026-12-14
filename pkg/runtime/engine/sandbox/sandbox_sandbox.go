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
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
	"github.com/apptainer/apptainer/pkg/sylog"
	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/term"
)

// defaultActionTimeout bounds the in-guest action when no runscript timeout
// is configured. It is applied to the exec handshake, as the guest-side
// kill, and as the sandbox's total-runtime cap.
const defaultActionTimeout = 10 * time.Minute

// sandboxNameRoot is the leading token of the microsandbox name; a monotonic
// suffix is appended for one-shot runs to keep names unique, and the instance
// name is used verbatim for instance runs so the sandbox is re-attachable.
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

	// One-shot launches get a unique name; instance mode uses the
	// deterministic name derived from the instance so the sandbox is
	// re-attachable by `instance stop`.
	name := sandboxNameFor(cfg)

	// The in-guest action is bounded by the configured runscript timeout,
	// falling back to the engine default. The same bound caps the sandbox's
	// total runtime (host-side drain), so a wedged guest cannot outlive the
	// deadline on either side.
	actionTimeout := cfg.RunscriptTimeout
	if actionTimeout <= 0 {
		actionTimeout = defaultActionTimeout
	}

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
	// The setuid helper (chroot + setgid + setuid + exec), resolved on the
	// host by the launcher and bind-mounted read-only into the VM. The engine
	// script calls it to drop to the caller and run the action, so the SIF
	// image need not ship a working `su`, `setpriv`, or PAM.
	//
	// We bind the helper's *parent directory* (a virtiofs dir mount) rather
	// than the file itself: a virtiofs single-file bind where the file is the
	// mountpoint root cannot be executed (the kernel refuses exec of the
	// mount's root file), but a dir bind with the file inside it works. Host
	// permissions are mirrored so the host's 0755 is honoured by the guest.
	helperPath := ""
	if cfg.HelperPath != "" {
		if fi, err := os.Stat(cfg.HelperPath); err == nil && fi.Mode().IsRegular() {
			binDir := filepath.Dir(cfg.HelperPath)
			name := filepath.Base(cfg.HelperPath)
			mounts["/apptainer-bin"] = msb.Mount.Bind(binDir, msb.MountOptions{
				Readonly:        true,
				HostPermissions: msb.HostPermissionsMirror,
			})
			helperPath = "/apptainer-bin/" + name
		} else {
			sylog.Debugf("sandbox-helper %q not found on host; the in-guest helper call will fail", cfg.HelperPath)
		}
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
		Caller:     caller,
		Action:     cfg.Command,
		Offset:     offset,
		Binds:      binds,
		Cwd:        cwd,
		Contain:    cfg.Contain,
		HelperPath: helperPath,
	})

	// execOpts that are safe in both the streaming (TTY) and blocking
	// (non-TTY) paths. TTY + stdin pipe are added only on the streaming path
	// (the blocking sb.Exec rejects a stdin pipe, see exec.go).
	//
	// APPTAINER_SANDBOX_DEBUG, when set on the host, is forwarded into the
	// guest exec so the in-guest script emits an identity/PAM diagnostic
	// (passwd/shadow rows, su binary, PAM stack) before the final `su`.
	var execEnv map[string]string
	if v := os.Getenv("APPTAINER_SANDBOX_DEBUG"); v != "" {
		execEnv = map[string]string{"APPTAINER_SANDBOX_DEBUG": v}
	}
	execOpts := []msb.ExecOption{
		msb.WithExecTimeout(actionTimeout),
	}
	if execEnv != nil {
		execOpts = append(execOpts, msb.WithExecEnv(execEnv))
	}
	streamOpts := []msb.ExecOption{
		msb.WithExecTimeout(actionTimeout),
		msb.WithExecTTY(true),
		msb.WithExecStdinPipe(),
	}
	if execEnv != nil {
		streamOpts = append(streamOpts, msb.WithExecEnv(execEnv))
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
	if cfg.Instance {
		// Instance mode: boot detached under the deterministic name and do not
		// auto-clean the resources, so the instance persists after this process
		// exits (until it is stopped). Treat a pre-existing sandbox of the same
		// name as a re-attach rather than an error. A per-action
		// WithExecTimeout still bounds the boot start/run action, but the
		// sandbox's total runtime is left unbounded (no WithMaxDuration) so it
		// does not self-destroy mid-session.
		sandboxOpts = append(sandboxOpts,
			msb.WithDetached(),
			msb.WithEphemeral(false),
		)
	} else {
		// One-shot mode: cap the sandbox's total runtime (host-side drain) as
		// a backstop against a wedged guest outliving its exec.
		sandboxOpts = append(sandboxOpts, msb.WithMaxDuration(actionTimeout))
	}

	if _, err := msb.EnsureRuntime(ctx, msb.RuntimeConfig{}, msb.InstallOptions{}); err != nil {
		return 1, fmt.Errorf("while ensuring the microsandbox runtime is available: %w", err)
	}

	var sb *msb.Sandbox
	var createErr error
	if cfg.Instance {
		sb, createErr = msb.ConnectOrCreateSandbox(ctx, name, sandboxOpts...)
	} else {
		sb, createErr = msb.CreateSandbox(ctx, name, sandboxOpts...)
	}
	if createErr != nil {
		// Best-effort cleanup of a half-created sandbox; no in-flight context.
		_ = msb.RemoveSandbox(context.Background(), name) //nolint:contextcheck
		return 1, fmt.Errorf("while creating the microsandbox: %w", createErr)
	}
	// Non-instance sandboxes are torn down (stop+close+remove) on return. An
	// instance sandbox is detached and must outlive this process, so only its
	// handle is released here (the VM keeps running for later stop/join).
	if cfg.Instance {
		defer func() { _ = sb.Close() }()
	} else {
		defer teardownSandbox(name, sb)
	}

	sylog.Debugf("launching sandbox %q: base=%s image=%s offset=%d cpus=%d mem=%dMiB upper=%dMiB instance=%v caller=%d:%d(%s)",
		name, baseImage, cfg.Image, offset, cpus, memMiB, upperMiB,
		cfg.Instance, caller.UID, caller.GID, caller.Name)

	execCtx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()

	// Act on terminator signals immediately so `kill`ing the apptainer
	// process stops the guest: the signal cancels the exec context (unblocking
	// the in-flight exec) and requests a VM kill. On a TTY, Ctrl-C is already
	// delivered to the guest through the pty, so SIGINT is not intercepted
	// locally (only SIGTERM/SIGHUP are); non-TTY SIGINT/SIGTERM/SIGHUP all stop
	// the VM.
	stopTermination := watchTermination(sb, onTTY(), cancel)
	defer stopTermination()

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

// watchTermination intercepts host terminator signals (SIGTERM, SIGHUP, and
// SIGINT when not on a TTY) and, on the first one, cancels the in-flight
// context (unblocking the exec) and requests a VM kill. It returns a
// function that stops the interception; the caller defers it.
//
// A signal is only ever swallowed once the VM is killed, otherwise the Go
// runtime's default (terminate the process) would be restored before the
// guest is stopped.
//
//nolint:contextcheck // the signal-handler goroutine uses context.Background for a kill-by-signal, deliberately
func watchTermination(sb *msb.Sandbox, onTTY bool, cancel context.CancelFunc) func() {
	signals := []os.Signal{syscall.SIGTERM, syscall.SIGHUP}
	if !onTTY {
		signals = append(signals, syscall.SIGINT)
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, signals...)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sig, ok := <-ch
		if !ok {
			return // no signal was intercepted; clean shutdown is handled elsewhere
		}
		sylog.Debugf("received %s, stopping the sandbox", sig)
		// Unblock the in-flight exec/recv loop first, then stop the VM.
		cancel()
		ctx, killCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer killCancel()
		if err := sb.Kill(ctx); err != nil {
			sylog.Debugf("sandbox kill failed: %v", err)
		}
	}()

	return func() {
		signal.Stop(ch)
		close(ch)
		wg.Wait()
	}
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

// sandboxNameFor determines the microsandbox name for this launch. Instance
// mode uses a deterministic name derived from the instance so the sandbox can
// be re-attached (e.g. by a later join or stop); one-shot launches use a
// unique, time-derived name.
func sandboxNameFor(cfg *config.Config) string {
	if cfg.Instance && cfg.InstanceName != "" {
		return sandboxInstanceName(cfg.InstanceName)
	}
	return sandboxNameRoot + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
}

// sandboxInstanceName builds the deterministic microsandbox name for an
// instance, distinct from the one-shot "apptainer-sandbox-*" namespace.
func sandboxInstanceName(instanceName string) string {
	return "apptainer-sbx-instance-" + instanceName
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

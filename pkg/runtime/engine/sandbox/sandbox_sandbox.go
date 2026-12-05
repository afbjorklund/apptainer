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

	msb "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
	"github.com/apptainer/apptainer/pkg/sylog"
)

// execTimeout bounds the in-guest action so a wedged guest cannot hang the
// host. It is applied both to the exec handshake and as the guest-side kill.
const execTimeout = 10 * time.Minute

// sandboxNameRoot is the leading token of the microsandbox name; a monotonic
// suffix is appended at launch time to keep names unique across runs.
const sandboxNameRoot = "apptainer-sandbox"

// Exec launches a SIF image inside a microsandbox and runs the requested
// action as the image's non-root user, returning the guest exit code.
//
// The guest root is composed entirely inside the microVM so no host-side
// re-pack / unsquash is required:
//
//  1. Bind the SIF file (read-only) into the guest as /sif.img (virtiofs).
//  2. squashfuse the image's squashfs partition over that file (offset N) into
//     a read-only directory.
//  3. overlay that directory (lower, read-only) with the writable ext4 upper
//     the runtime provisions as the flat root.
//  4. chroot into the merged root and run the SIF's own action as the first
//     non-root user listed in the image's /etc/passwd (root is never the
//     default when a valid non-root entry exists).
//
// The boot base image supplies the shell, squashfuse, and util-linux; see
// config.DefaultBaseImage.
//
//nolint:funlen // the guest launch is a linear sequence of distinct steps
func Exec(ctx context.Context, cfg *config.Config) (int, error) {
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
	var labels map[string]string
	if len(cfg.Labels) > 0 {
		labels = cfg.Labels
	} else {
		labels = map[string]string{"apptainer.image": shortName(cfg.Image)}
	}

	name := sandboxNameRoot + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	script := buildEngineScript(cfg.User, cfg.Command, offset)

	var opts []msb.SandboxOption
	opts = append(opts,
		msb.WithImage(baseImage),
		msb.WithRootDisk(msb.RootDisk.Flat(msb.RootDiskFlatOptions{SizeMiB: uint32(upperMiB)})),
		msb.WithMounts(map[string]msb.MountConfig{
			"/sif.img": msb.Mount.Bind(cfg.Image, msb.MountOptions{Readonly: true}),
		}),
		msb.WithMemory(uint32(memMiB)),
		msb.WithCPUs(uint8(cpus)), //nolint:gosec // cpus is clamped to 1..255 by clampCPUs
		msb.WithLabels(labels),
	)
	if cfg.NetworkPublic {
		opts = append(opts, msb.WithNetwork(msb.NetworkPolicy.FromProfiles(msb.NetworkProfilePublic)))
	}
	if cfg.Quiet {
		opts = append(opts, msb.WithQuietLogs())
	}

	// Ensure the libkrun / msb runtime is present (idempotent; no-op if the
	// user already provisioned it or it ships with the SDK).
	if _, err := msb.EnsureRuntime(ctx, msb.RuntimeConfig{}, msb.InstallOptions{}); err != nil {
		return 1, fmt.Errorf("while ensuring the microsandbox runtime is available: %w", err)
	}

	sb, err := msb.CreateSandbox(ctx, name, opts...)
	if err != nil {
		// Best-effort cleanup of a half-created sandbox; no in-flight
		// context to propagate to.
		_ = msb.RemoveSandbox(context.Background(), name) //nolint:contextcheck
		return 1, fmt.Errorf("while creating the microsandbox: %w", err)
	}
	defer teardownSandbox(name, sb)

	sylog.Debugf("launching sandbox %q: base=%s image=%s offset=%d cpus=%d mem=%dMiB upper=%dMiB",
		name, baseImage, cfg.Image, offset, cpus, memMiB, upperMiB)

	execCtx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()

	out, execErr := sb.Exec(execCtx, "/bin/sh", []string{"-c", script}, msb.WithExecTimeout(execTimeout))
	if execErr != nil {
		return 1, fmt.Errorf("while running in the microsandbox: %w", execErr)
	}

	writeGuest(os.Stderr, out.Stderr())
	writeGuest(os.Stdout, out.Stdout())
	return out.ExitCode(), nil
}

// teardownSandbox stops, closes, and removes the sandbox. Stop drains any
// running processes; Close releases the handle; RemoveSandbox deletes the
// on-disk resources. Uses a background context and a 30 s timeout so the
// cleanup path never blocks on an already-canceled caller context; errors
// are best-effort (a wedged guest should not prevent the host from exiting
// with the correct exit code).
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

// Copyright (c) Contributors to the Apptainer project, established as
//   Apptainer a Series of LF Projects LLC.
//   For website terms of use, trademark policy, privacy policy and other
//   project policies see https://lfprojects.org/policies
// Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
// This software is licensed under a 3-clause BSD license. Please consult the
// LICENSE.md file distributed with the sources of this project regarding your
// rights to use or distribute this software.

package launch

import (
	"context"
	"fmt"

	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox"
	sandboxConfig "github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
	"github.com/apptainer/apptainer/pkg/sylog"
)

// execSandbox is the microVM (sandbox engine) launch path. It is distinct
// from the default user namespace path; it configures and hands off to the
// sandbox engine in-process.
//
// Phase 1 only: assembles the Config and dispatches to the engine, which
// currently returns a "not yet implemented" error. Later phases implement
// the runtime (rootfs extraction, in-guest overlay, user selection,
// stdio wiring, exit-code propagation).
func (l *Launcher) execSandbox(ctx context.Context, image string, args []string, instanceName string) (int, error) {
	cfg := sandboxConfig.NewConfig()
	cfg.Image = image
	cfg.Command = args
	cfg.CPUs = l.sandboxCPUs()
	cfg.MemMiB = l.sandboxMemMiB()
	cfg.UpperMiB = l.sandboxUpperMiB()

	if instanceName != "" {
		cfg.Instance = true
	}

	sylog.Debugf("sandbox engine dispatch: image=%s cpus=%d mem=%dMiB upper=%dMiB instance=%v",
		image, cfg.CPUs, cfg.MemMiB, cfg.UpperMiB, cfg.Instance)

	code, execErr := sandbox.Exec(ctx, cfg)
	if execErr != nil {
		return code, fmt.Errorf("while executing in sandbox: %w", execErr)
	}
	return code, nil
}

// sandboxCPUs returns the configured sandbox vCPU count, using the engine
// default when none was supplied on the command line.
func (l *Launcher) sandboxCPUs() int {
	if l.cfg.SandboxCPUs > 0 {
		return l.cfg.SandboxCPUs
	}
	return sandboxConfig.DefaultCPUs
}

// sandboxMemMiB returns the configured sandbox memory reservation.
func (l *Launcher) sandboxMemMiB() int {
	if l.cfg.SandboxMemMiB > 0 {
		return l.cfg.SandboxMemMiB
	}
	return sandboxConfig.DefaultMemMiB
}

// sandboxUpperMiB returns the configured sandbox writable root disk size.
func (l *Launcher) sandboxUpperMiB() int {
	if l.cfg.SandboxUpperMiB > 0 {
		return l.cfg.SandboxUpperMiB
	}
	return sandboxConfig.DefaultUpperMiB
}

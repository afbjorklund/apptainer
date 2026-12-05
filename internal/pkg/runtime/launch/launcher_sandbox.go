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
	"os"

	apptainerConfig "github.com/apptainer/apptainer/pkg/runtime/engine/apptainer/config"
	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox"
	sandboxConfig "github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
	"github.com/apptainer/apptainer/pkg/sylog"
)

// execSandbox is the microVM (sandbox engine) launch path. It is distinct
// from the default user namespace path; it configures and hands off to the
// sandbox engine in-process.
//
// The engine boots the base image, binds the SIF read-only, composes the
// guest root from the SIF's squashfs partition plus the writable ext4 upper,
// and runs the requested action as the caller.
//
// The caller identity mirrors apptainer's model: the host's current user is
// resolved from the host's /etc/passwd (never out of the image, never root
// by default). The host home directory is shared with the guest (apptainer's
// model, not the docker model) unless --contain / --nohome are set.
func (l *Launcher) execSandbox(ctx context.Context, image string, args []string, instanceName string) (int, error) {
	cfg := sandboxConfig.NewConfig()
	cfg.Image = image
	cfg.Command = args
	cfg.CPUs = l.sandboxCPUs()
	cfg.MemMiB = l.sandboxMemMiB()
	cfg.UpperMiB = l.sandboxUpperMiB()
	cfg.BaseImage = sandboxConfig.DefaultBaseImage
	cfg.NetworkPublic = true // only needed to (transiently) apk-add tooling in the base image
	cfg.NoHome = l.cfg.NoHome
	cfg.Contain = l.cfg.Contain || l.cfg.ContainAll

	// Wire -B/--bind (host directories) into the engine as explicit binds.
	// The caller's home is handled separately by the engine (apptainer's
	// model); these are the user-supplied additional binds.
	if binds, err := apptainerConfig.ParseBindPath(l.cfg.BindPaths); err != nil {
		return 1, fmt.Errorf("while parsing bind paths: %w", err)
	} else {
		for _, b := range binds {
			cfg.Bindings = append(cfg.Bindings, sandboxConfig.Binding{
				Src:      b.Source,
				Dst:      b.Destination,
				Readonly: b.Readonly(),
			})
		}
	}

	// Resolve the caller identity (the host's current user) and set it in
	// the engine config; never default to root, never pick out of the image.
	call, err := sandbox.CallerFromHost()
	if err != nil {
		return 1, fmt.Errorf("while resolving the calling user: %w", err)
	}
	cfg.Caller = call

	// GPU / CDI / network are not supported in the sandbox (microVM) engine.
	// Rather than silently dropping them, fail with a clear error.
	if l.cfg.Nvidia || l.cfg.NvCCLI {
		return 1, errSandboxUnsupported("--nv, --nvccli (GPU/NVIDIA) are not supported in sandbox mode yet")
	}
	if l.cfg.Rocm {
		return 1, errSandboxUnsupported("--rocm is not supported in sandbox mode yet")
	}
	if len(l.cfg.Devices) > 0 {
		return 1, errSandboxUnsupported("device passing (--device) is not supported in sandbox mode yet")
	}
	if len(l.cfg.CdiDirs) > 0 {
		return 1, errSandboxUnsupported("CDI (--cdi-dirs) is not supported in sandbox mode yet")
	}
	if l.cfg.Network != "" || l.cfg.IntelHpu {
		return 1, errSandboxUnsupported("--net/--intelhpu are not supported in sandbox mode yet")
	}

	sylog.Debugf("sandbox engine dispatch: image=%s cpus=%d mem=%dMiB upper=%dMiB instance=%v base=%s caller=%d:%d(%s)",
		image, cfg.CPUs, cfg.MemMiB, cfg.UpperMiB, cfg.Instance, cfg.BaseImage,
		cfg.Caller.UID, cfg.Caller.GID, cfg.Caller.Name)

	code, execErr := sandbox.Exec(ctx, cfg)
	if execErr != nil {
		return code, fmt.Errorf("while executing in sandbox: %w", execErr)
	}
	if code != 0 {
		os.Exit(code) // propagate the guest exit code
	}
	return 0, nil
}

// errSandboxUnsupported wraps a feature that the sandbox engine does not
// yet provide. It is a hard error so users get a clear message rather than
// a silent no-op.
func errSandboxUnsupported(feature string) error {
	return fmt.Errorf("%s", feature)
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

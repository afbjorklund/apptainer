// Copyright (c) Contributors to the Apptainer project, established as
//   Apptainer a Series of LF Projects LLC.
//   For website terms of use, trademark policy, privacy policy and other
//   project policies see https://lfprojects.org/policies
// Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
// This software is licensed under a 3-clause BSD license. Please consult the
// LICENSE.md file distributed with the sources of this project regarding your
// rights to use or distribute this software.

package cli

import (
	"github.com/apptainer/apptainer/pkg/cmdline"
)

// --sandbox
//
// EnvKeys is intentionally empty: the bare "SANDBOX" environment variable is
// already used by `apptainer build --sandbox` and `apptainer pull --sandbox`
// (sandbox *image* format). Setting APPTAINER_SANDBOX=1 in the environment
// would silently redirect the action commands to the microVM engine.
// A dedicated selector (e.g. APPTAINER_ENGINE) will be added in a future
// release.
var actionSandboxFlag = cmdline.Flag{
	ID:           "sandboxFlag",
	Value:        &sandbox,
	DefaultValue: false,
	Name:         "sandbox",
	Usage:        "launch the image inside a microVM (uses the microsandbox engine) instead of the default user namespace engine",
	EnvKeys:      []string{},
}

// --sandbox-cpus
var actionSandboxCPUsFlag = cmdline.Flag{
	ID:           "sandboxCPUsFlag",
	Value:        &sandboxCPUs,
	DefaultValue: 1,
	Name:         "sandbox-cpus",
	Usage:        "number of vCPUs to pass to the microsandbox (with --sandbox; default 1)",
	EnvKeys:      []string{"SANDBOX_CPUS"},
}

// --sandbox-mem
var actionSandboxMemFlag = cmdline.Flag{
	ID:           "sandboxMemFlag",
	Value:        &sandboxMemMiB,
	DefaultValue: 1024,
	Name:         "sandbox-mem",
	Usage:        "sandbox memory reservation in MiB (with --sandbox; default 1024)",
	EnvKeys:      []string{"SANDBOX_MEM"},
}

// --sandbox-rootdisk
var actionSandboxRootDiskFlag = cmdline.Flag{
	ID:           "sandboxRootDiskFlag",
	Value:        &sandboxRootMiB,
	DefaultValue: 2048,
	Name:         "sandbox-rootdisk",
	Usage:        "sandbox writable root disk reservation in MiB (with --sandbox; default 2048)",
	EnvKeys:      []string{"SANDBOX_ROOTDISK"},
}

// --sandbox-quiet
var actionSandboxQuietFlag = cmdline.Flag{
	ID:           "sandboxQuietFlag",
	Value:        &sandboxQuiet,
	DefaultValue: false,
	Name:         "sandbox-quiet",
	Usage:        "suppress sandbox-level log output (with --sandbox)",
	EnvKeys:      []string{"SANDBOX_QUIET"},
}

// --sandbox-label
var actionSandboxLabelFlag = cmdline.Flag{
	ID:           "sandboxLabelFlag",
	Value:        &sandboxLabels,
	DefaultValue: cmdline.StringArray{}, // to allow repeating the flag
	Name:         "sandbox-label",
	Usage:        "KEY=VAL metadata recorded on the sandbox (with --sandbox; repeatable)",
	EnvKeys:      []string{"SANDBOX_LABEL"},
	EnvHandler:   cmdline.EnvAppendValue,
}

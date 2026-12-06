// Copyright (c) Contributors to the Apptainer project, established as
//   Apptainer a Series of LF Projects LLC.
//   For website terms of use, trademark policy, privacy policy and other
//   project policies see https://lfprojects.org/policies
// Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
// This software is licensed under a 3-clause BSD license. Please consult the
// LICENSE.md file distributed with the sources of this project regarding your
// rights to use or distribute this software.

package actions

import (
	"strconv"
	"strings"
	"testing"

	"github.com/apptainer/apptainer/e2e/internal/e2e"
	"github.com/apptainer/apptainer/internal/pkg/test/tool/exec"
)

// requireSandboxEngine gates a sandbox (microVM) e2e test on the installed
// apptainer binary being built with the sandbox_engine tag and the microVM
// runtime being available. It runs a minimal `exec --sandbox` and skips the
// test when either is missing.
//
// An untagged binary fails fast with "not built" (no runtime is touched); a
// tagged binary boots a one-shot VM, which also warms the base-image cache for
// the rest of the group.
func requireSandboxEngine(t *testing.T, env e2e.TestEnv) {
	t.Helper()
	e2e.EnsureImage(t, env)

	r := exec.Command(env.CmdPath, "exec", "--sandbox", env.ImagePath, "true").Run(t)
	if r.ExitCode != 0 {
		out := strings.TrimSpace(r.Stdout() + r.Stderr())
		t.Skipf("sandbox (microVM) engine unavailable: %s", out)
	}
}

// sandboxExec exercises the core `exec` path: output, a non-zero exit code, and
// a zero exit code.
func (c actionTests) sandboxExec(t *testing.T) {
	requireSandboxEngine(t, c.env)
	e2e.EnsureImage(t, c.env)

	tests := []struct {
		name string
		args []string
		exit int
		want string
	}{
		{
			name: "echo",
			args: []string{"--sandbox", c.env.ImagePath, "echo", "sandbox-ok"},
			exit: 0,
			want: "sandbox-ok",
		},
		{
			name: "true",
			args: []string{"--sandbox", c.env.ImagePath, "/bin/true"},
			exit: 0,
		},
		{
			name: "exit-code-42",
			args: []string{"--sandbox", c.env.ImagePath, "/bin/sh", "-c", "exit 42"},
			exit: 42,
		},
	}
	for _, tt := range tests {
		c.env.RunApptainer(
			t,
			e2e.AsSubtest(tt.name),
			e2e.WithProfile(e2e.UserProfile),
			e2e.WithCommand("exec"),
			e2e.WithArgs(tt.args...),
			e2e.ExpectExit(tt.exit, mustContain(tt.want)),
		)
	}
}

// sandboxUser verifies the caller's host identity is mirrored into the guest
// (apptainer's identity model): the guest runs as the host uid and never as
// root by default.
func (c actionTests) sandboxUser(t *testing.T) {
	requireSandboxEngine(t, c.env)
	e2e.EnsureImage(t, c.env)

	uid := e2e.UserProfile.HostUser(t).UID
	c.env.RunApptainer(
		t,
		e2e.AsSubtest("uid"),
		e2e.WithProfile(e2e.UserProfile),
		e2e.WithCommand("exec"),
		e2e.WithArgs("--sandbox", c.env.ImagePath, "id", "-u"),
		e2e.ExpectExit(0,
			e2e.ExpectOutput(e2e.ExactMatch, strconv.Itoa(int(uid))+"\n"),
		),
	)
}

// sandboxCPUs verifies the --sandbox-cpus resource is honored in-guest.
func (c actionTests) sandboxCPUs(t *testing.T) {
	requireSandboxEngine(t, c.env)
	e2e.EnsureImage(t, c.env)

	c.env.RunApptainer(
		t,
		e2e.AsSubtest("cpus-2"),
		e2e.WithProfile(e2e.UserProfile),
		e2e.WithCommand("exec"),
		e2e.WithArgs("--sandbox", "--sandbox-cpus", "2", c.env.ImagePath, "nproc"),
		e2e.ExpectExit(0,
			e2e.ExpectOutput(e2e.ExactMatch, "2\n"),
		),
	)
}

// sandboxUnsupportedFlags verifies the flags the microVM engine does not yet
// support fail cleanly with a clear message (rather than silently no-op'ing).
func (c actionTests) sandboxUnsupportedFlags(t *testing.T) {
	requireSandboxEngine(t, c.env)
	e2e.EnsureImage(t, c.env)

	tests := []struct {
		name string
		args []string
	}{
		{name: "nv", args: []string{"--sandbox", "--nv", c.env.ImagePath, "true"}},
		{name: "nvccli", args: []string{"--sandbox", "--nvccli", c.env.ImagePath, "true"}},
		{name: "rocm", args: []string{"--sandbox", "--rocm", c.env.ImagePath, "true"}},
		{name: "device", args: []string{"--sandbox", "--device", "/dev/null", c.env.ImagePath, "true"}},
	}
	for _, tt := range tests {
		c.env.RunApptainer(
			t,
			e2e.AsSubtest(tt.name),
			e2e.WithProfile(e2e.UserProfile),
			e2e.WithCommand("exec"),
			e2e.WithArgs(tt.args...),
			e2e.ExpectExit(255,
				e2e.ExpectError(e2e.ContainMatch, "not supported in sandbox mode"),
			),
		)
	}
}

// sandboxRun verifies the image's custom %runscript executes in the guest.
func (c actionTests) sandboxRun(t *testing.T) {
	requireSandboxEngine(t, c.env)
	e2e.EnsureImage(t, c.env)

	c.env.RunApptainer(
		t,
		e2e.AsSubtest("runscript"),
		e2e.WithProfile(e2e.UserProfile),
		e2e.WithCommand("run"),
		e2e.WithArgs("--sandbox", c.env.ImagePath, "echo", "runscript-ran"),
		e2e.ExpectExit(0,
			e2e.ExpectOutput(e2e.ContainMatch, "runscript-ran"),
		),
	)
}

// sandboxTestAction verifies the image's %test action executes in the guest.
func (c actionTests) sandboxTestAction(t *testing.T) {
	requireSandboxEngine(t, c.env)
	e2e.EnsureImage(t, c.env)

	c.env.RunApptainer(
		t,
		e2e.AsSubtest("test"),
		e2e.WithProfile(e2e.UserProfile),
		e2e.WithCommand("test"),
		e2e.WithArgs("--sandbox", c.env.ImagePath, "true"),
		e2e.ExpectExit(0),
	)
}

// mustContain is a small helper to build a ContainMatch output expectation,
// returning a nil (no-op) op when the expected string is empty.
func mustContain(s string) e2e.ApptainerCmdResultOp {
	if s == "" {
		return nil
	}
	return e2e.ExpectOutput(e2e.ContainMatch, s)
}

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
	"path/filepath"
	"testing"

	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
	"github.com/stretchr/testify/assert"
)

func TestClampCPUs(t *testing.T) {
	cases := []struct {
		name string
		in   int
		def  int
		want int
	}{
		{name: "normal", in: 2, def: 1, want: 2},
		{name: "zero->def", in: 0, def: 1, want: 1},
		{name: "over-max->def", in: 256, def: 1, want: 1},
		{name: "at-max", in: 255, def: 1, want: 255},
		{name: "at-min", in: 1, def: 1, want: 1},
		{name: "negative->def", in: -1, def: 4, want: 4},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, clampCPUs(c.in, c.def))
		})
	}
}

func TestShortName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "/tmp/foo.sif", want: "foo.sif"},
		{in: "relative.sif", want: "relative.sif"},
		{in: "a/b/c/d.sif", want: "d.sif"},
		{in: "/", want: ""},
		{in: "", want: ""},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			assert.Equal(t, c.want, shortName(c.in))
		})
	}
	assert.Equal(t, filepath.Base("/tmp/x/y.sif"), shortName("/tmp/x/y.sif"))
}

func TestIsShellAction(t *testing.T) {
	cases := []struct {
		name   string
		action []string
		want   bool
	}{
		{name: "empty", action: nil, want: true},
		{name: "shell-action-path", action: []string{"/.singularity.d/actions/shell"}, want: true},
		{name: "shell-with-trailing", action: []string{"/.singularity.d/actions/shell", "bash"}, want: true},
		{name: "run", action: []string{"/.singularity.d/actions/run", "echo"}, want: false},
		{name: "exec", action: []string{"/.singularity.d/actions/exec", "true"}, want: false},
		{name: "test", action: []string{"/.singularity.d/actions/test"}, want: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isShellAction(c.action))
		})
	}
}

func TestBuildEngineScriptAction(t *testing.T) {
	p := engineScriptParams{
		Caller: &config.GuestUser{
			Name:  "dev",
			UID:   1000,
			GID:   1000,
			Dir:   "/home/dev",
			Shell: "/bin/bash",
		},
		Action: []string{"/.singularity.d/actions/run", "hello"},
		Offset: 36864,
	}
	script := buildEngineScript(p)

	// Composition
	assert.Contains(t, script, "offset=36864")
	assert.Contains(t, script, "squashfuse")
	assert.Contains(t, script, "lowerdir=/squash")
	// Caller identity (replaces the old user-discovery defaults)
	assert.Contains(t, script, "CALLER_NAME='dev'")
	assert.Contains(t, script, "CALLER_UID=1000")
	assert.Contains(t, script, "CALLER_HOME='/home/dev'")
	// Identity patching
	assert.Contains(t, script, "/merged/etc/passwd")
	assert.Contains(t, script, "/merged/etc/group")
	assert.Contains(t, script, "APPTAINER")
	// Action command
	assert.Contains(t, script, "actions/run")
	assert.Contains(t, script, "hello")
	// Exec the action as the caller, in the caller's /bin/sh.
	assert.Contains(t, script, `su "$CALLER_NAME" -s /bin/sh -c`)

	// No user-selection: the SIF's own user should never be picked.
	assert.NotContains(t, script, "USER_ROW")
	assert.NotContains(t, script, "awk.*$3 >= 1000")
}

func TestBuildEngineScriptShell(t *testing.T) {
	p := engineScriptParams{
		Caller: &config.GuestUser{
			Name:  "dev",
			UID:   1000,
			GID:   1000,
			Dir:   "/home/dev",
			Shell: "/bin/bash",
		},
		Action: []string{"/.singularity.d/actions/shell"},
		Offset: 0,
	}
	script := buildEngineScript(p)

	// Resolves the caller's shell from /etc/passwd
	assert.Contains(t, script, "USER_SHELL=$")
	assert.Contains(t, script, "/merged/etc/passwd")
	// su to the caller, starting the caller's shell (passed as $0)
	assert.Contains(t, script, `exec "$0"`)
	assert.Contains(t, script, `"$USER_SHELL"`)
	// The shell pins the prompt (PS1) for bash via PROMPT_COMMAND
	assert.Contains(t, script, "Apptainer> ")
	assert.Contains(t, script, "PROMPT_COMMAND")
}

func TestBuildEngineScriptBinds(t *testing.T) {
	p := engineScriptParams{
		Caller: &config.GuestUser{
			Name: "dev",
			UID:  1000,
			GID:  1000,
			Dir:  "/home/dev",
		},
		Action: []string{"/.singularity.d/actions/exec", "whoami"},
		Offset: 0,
		Binds: []bindMount{
			{Src: "/host-home", Dst: "/home/dev"},
			{Src: "/host-bind-0", Dst: "/data", RO: true},
		},
	}
	script := buildEngineScript(p)
	assert.Contains(t, script, "mount --bind")
	assert.Contains(t, script, "'/host-home'")
	assert.Contains(t, script, "'/merged/home/dev'")
	// A read-only bind mounts with ",ro"
	assert.Contains(t, script, "mount --bind,ro '/host-bind-0' '/merged/data'")
}

func TestBuildEngineScriptContain(t *testing.T) {
	p := engineScriptParams{
		Caller: &config.GuestUser{
			Name: "dev",
			UID:  1000,
			GID:  1000,
			Dir:  "/home/dev",
		},
		Action:  []string{"/.singularity.d/actions/exec", "whoami"},
		Offset:  0,
		Contain: true,
	}
	script := buildEngineScript(p)
	// --contain shadows /tmp (and /var/tmp) with fresh tmpfs owned by the caller
	assert.Contains(t, script, "mount -t tmpfs tmpfs /merged/tmp")
	assert.Contains(t, script, "mount -t tmpfs tmpfs /merged/var/tmp")
	assert.Contains(t, script, "chown 1000:1000 /merged/tmp /merged/var/tmp")
	// No home bind is mounted when home is not shared under --contain
	assert.NotContains(t, script, "mount --bind '/host-home'")
}

func TestBuildEngineScriptCwd(t *testing.T) {
	p := engineScriptParams{
		Caller: &config.GuestUser{
			Name: "dev",
			UID:  1000,
			GID:  1000,
			Dir:  "/home/dev",
		},
		Action: []string{"/.singularity.d/actions/run", "hello"},
		Offset: 0,
		Cwd:    "/srv/work",
	}
	script := buildEngineScript(p)
	// The action starts in the host cwd, falling back to the home then /.
	// The cwd path is shell-quoted (and re-quoted when the inner command is
	// passed to su -c), so assert on the unquoted fallback chain and the
	// presence of the path.
	assert.Contains(t, script, "cd ${HOME:-/} 2>/dev/null || cd /")
	assert.Contains(t, script, "/srv/work")
}

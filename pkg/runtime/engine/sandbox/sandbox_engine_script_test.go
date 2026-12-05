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

func TestBuildEngineScriptShape(t *testing.T) {
	script := buildEngineScript("", []string{"/.singularity.d/actions/run", "hello"}, 36864)
	// The script must reference the SIF offset, the overlay lower,
	// the squashfuse invocation, and the su invocation.
	assert.Contains(t, script, "offset=36864")
	assert.Contains(t, script, "squashfuse")
	assert.Contains(t, script, "lowerdir=/squash")
	assert.Contains(t, script, "su -s /bin/sh \"$USER_ROW\" -c")
	// The action path and arguments must both be present.
	assert.Contains(t, script, "actions/run")
	assert.Contains(t, script, "hello")
	// Non-root default: pick from /etc/passwd, fallback to root.
	assert.Contains(t, script, "/merged/etc/passwd")
	assert.Contains(t, script, "USER_ROW=root")
}

func TestBuildEngineScriptUserForced(t *testing.T) {
	script := buildEngineScript("tester", nil, 0)
	assert.Contains(t, script, "USER_ROW='tester'")
	// No action: the inner program should still run (the user will see the shell
	// they asked for via the su invocation).
	assert.Contains(t, script, "su -s /bin/sh")
}

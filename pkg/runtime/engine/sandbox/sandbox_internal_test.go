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
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveSquashfsOffset verifies the SIF rootfs partition offset lookup.
// The committed busybox test SIFs carry a squashfs rootfs, so the offset must
// resolve to a positive value; a non-SIF file must fail.
func TestResolveSquashfsOffset(t *testing.T) {
	sif := filepath.Join("..", "..", "..", "..", "e2e", "testdata", "busybox_"+runtime.GOARCH+".sif")
	if _, err := os.Stat(sif); err != nil {
		t.Skipf("test SIF %q not present: %v", sif, err)
	}
	offset, err := resolveSquashfsOffset(sif)
	require.NoError(t, err, "expected a squashfs rootfs in the committed test SIF")
	assert.Greater(t, offset, uint64(0), "squashfs partition offset must be non-zero")

	// A plain file is not a SIF with a squashfs rootfs: must error.
	dir := t.TempDir()
	fn := filepath.Join(dir, "not-a-sif")
	require.NoError(t, os.WriteFile(fn, []byte("definitely not a sif\n"), 0o600))
	_, err = resolveSquashfsOffset(fn)
	assert.Error(t, err)
}

// shellSingleQuote wraps a string in single quotes, escaping embedded quotes.
func TestShellSingleQuote(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		expect string
	}{
		{name: "no quotes", in: "hello", expect: `'hello'`},
		// expected:  'it'\''s'
		{name: "single quote", in: `it's`, expect: `'it'\''s'`},
		// expected:  'a"b'\''c'
		{name: "both quotes", in: `a"b'c`, expect: `'a"b'\''c'`},
		{name: "empty", in: "", expect: `''`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.expect, shellSingleQuote(c.in))
		})
	}
}

func TestActionShellString(t *testing.T) {
	got := actionShellString([]string{
		"/.singularity.d/actions/run",
		"--flag",
		"value with space",
	})
	want := `cd / && exec '/.singularity.d/actions/run' '--flag' 'value with space' `
	assert.Equal(t, want, got)
}

func TestSandboxInstanceName(t *testing.T) {
	assert.Equal(t, "apptainer-sbx-instance-alpha", sandboxInstanceName("alpha"))
	assert.Equal(t, "apptainer-sbx-instance-a.b-c", sandboxInstanceName("a.b-c"))
}

func TestSandboxNameFor(t *testing.T) {
	// One-shot: time-derived unique name under the one-shot root.
	one := sandboxNameFor(&config.Config{})
	assert.Contains(t, one, "apptainer-sandbox-")
	assert.NotEqual(t, "apptainer-sandbox-", one)

	// Instance: deterministic name derived from the instance name.
	inst := sandboxNameFor(&config.Config{Instance: true, InstanceName: "alpha"})
	assert.Equal(t, sandboxInstanceName("alpha"), inst)

	// Instance without a name falls back to the one-shot naming.
	noName := sandboxNameFor(&config.Config{Instance: true})
	assert.Contains(t, noName, "apptainer-sandbox-")
}

func TestConfigSandboxFieldsRoundTrip(t *testing.T) {
	c := config.NewConfig()
	c.Quiet = true
	c.Instance = true
	c.InstanceName = "alpha"
	c.RunscriptTimeout = 42 * time.Second
	c.Labels = map[string]string{"k": "v"}

	assert.True(t, c.Quiet)
	assert.True(t, c.Instance)
	assert.Equal(t, "alpha", c.InstanceName)
	assert.Equal(t, 42*time.Second, c.RunscriptTimeout)
	assert.Equal(t, map[string]string{"k": "v"}, c.Labels)
}

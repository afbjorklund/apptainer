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
	"os"
	"path/filepath"
	"testing"
	"time"

	apptainerImage "github.com/apptainer/apptainer/pkg/image"
	apptainerConfig "github.com/apptainer/apptainer/pkg/runtime/engine/apptainer/config"
	sandboxConfig "github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOptSandboxRoundTrip(t *testing.T) {
	// The Opt* functions are pure closures over launchOptions; apply them to a
	// zero value and check each field lands where it is supposed to.
	lo := launchOptions{}

	require.NoError(t, OptSandbox(true)(&lo))
	require.NoError(t, OptSandboxCPUs(4)(&lo))
	require.NoError(t, OptSandboxMemMiB(2048)(&lo))
	require.NoError(t, OptSandboxUpperMiB(4096)(&lo))
	require.NoError(t, OptSandboxQuiet(true)(&lo))
	require.NoError(t, OptSandboxLabels([]string{"a=b", "c=d"})(&lo))

	assert.True(t, lo.Sandbox)
	assert.Equal(t, 4, lo.SandboxCPUs)
	assert.Equal(t, 2048, lo.SandboxMemMiB)
	assert.Equal(t, 4096, lo.SandboxUpperMiB)
	assert.True(t, lo.SandboxQuiet)
	assert.Equal(t, []string{"a=b", "c=d"}, lo.SandboxLabels)
}

func TestEnsureLeadingSlash(t *testing.T) {
	cases := []struct{ in, want string }{
		{in: "", want: "/"},
		{in: "/", want: "/"},
		{in: "data", want: "/data"},
		{in: "/data", want: "/data"},
		{in: "a/b", want: "/a/b"},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, ensureLeadingSlash(c.in), c.in)
	}
}

func TestParseSandboxLabels(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want map[string]string
	}{
		{name: "nil", in: nil, want: map[string]string{}},
		{name: "empty", in: []string{}, want: map[string]string{}},
		{name: "one", in: []string{"foo=bar"}, want: map[string]string{"foo": "bar"}},
		{name: "value-with-equals", in: []string{"k=a=b"}, want: map[string]string{"k": "a=b"}},
		{name: "empty-value", in: []string{"k="}, want: map[string]string{"k": ""}},
		{name: "malformed-ignored", in: []string{"noequals", "=val", "ok=1"}, want: map[string]string{"ok": "1"}},
		{name: "repeatable", in: []string{"a=1", "b=2", "a=3"}, want: map[string]string{"a": "3", "b": "2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, parseSandboxLabels(c.in))
		})
	}
}

func TestParseRunscriptTimeout(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    time.Duration
		wantErr bool
	}{
		{name: "seconds", in: "90s", want: 90 * time.Second},
		{name: "minutes", in: "5m", want: 5 * time.Minute},
		{name: "zero->err", in: "0s", wantErr: true},
		{name: "negative->err", in: "-1m", wantErr: true},
		{name: "invalid->err", in: "ten-minutes", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseRunscriptTimeout(c.in)
			if c.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
}

func TestSelectDataPartition(t *testing.T) {
	parts := []apptainerImage.Section{
		{ID: 1, Offset: 100, Type: apptainerImage.SQUASHFS},
		{ID: 5, Offset: 200, Type: apptainerImage.EXT3},
	}
	assert.Equal(t, parts[0], selectDataPartition(parts, ""))
	assert.Equal(t, parts[1], selectDataPartition(parts, "5"))
	// Unknown or non-numeric ID falls back to the first.
	assert.Equal(t, parts[0], selectDataPartition(parts, "0"))
	assert.Equal(t, parts[0], selectDataPartition(parts, "abc"))
}

func TestClassifyBindSourceDirectory(t *testing.T) {
	dir := t.TempDir()
	bp := &apptainerConfig.BindPath{
		Source:      dir,
		Destination: "/data",
		Options:     map[string]*apptainerConfig.BindOption{},
	}
	got, err := classifyBindSource(*bp)
	require.NoError(t, err)
	assert.Equal(t, sandboxConfig.BindingKindDir, got.Kind)
	assert.Equal(t, dir, got.Src)
	assert.Equal(t, "/data", got.Dst)
	assert.Empty(t, got.Fstype)
	assert.Empty(t, got.SubPath)
}

func TestClassifyBindSourceArchive(t *testing.T) {
	bp := &apptainerConfig.BindPath{
		Source:      "/some/data.tar.gz", // need not exist for the archive path
		Destination: "/in",
		Options: map[string]*apptainerConfig.BindOption{
			"archive-src": {Value: "/inputs"},
		},
	}
	got, err := classifyBindSource(*bp)
	require.NoError(t, err)
	assert.Equal(t, sandboxConfig.BindingKindArchive, got.Kind)
	assert.Equal(t, "archive", got.Fstype)
	assert.Equal(t, "/inputs", got.SubPath)
	assert.True(t, got.Readonly, "archive binds are always read-only")
	assert.Equal(t, "/in", got.Dst)
}

func TestClassifyBindSourceArchiveDefaultSubPath(t *testing.T) {
	bp := &apptainerConfig.BindPath{
		Source:      "/some/data.tar",
		Destination: "/in",
		Options:     map[string]*apptainerConfig.BindOption{},
	}
	// archive-src set to empty value normalises to "/"
	bp.Options["archive-src"] = &apptainerConfig.BindOption{Value: ""}
	got, err := classifyBindSource(*bp)
	require.NoError(t, err)
	assert.Equal(t, sandboxConfig.BindingKindArchive, got.Kind)
	assert.Equal(t, "/", got.SubPath)
}

func TestClassifyBindSourceImageMissing(t *testing.T) {
	// image-src points at a non-existent file: building the binding (which
	// reads the image) must surface an error.
	bp := &apptainerConfig.BindPath{
		Source:      filepath.Join(t.TempDir(), "nope.sif"),
		Destination: "/data",
		Options: map[string]*apptainerConfig.BindOption{
			"image-src": {Value: "/"},
		},
	}
	_, err := classifyBindSource(*bp)
	assert.Error(t, err)
}

func TestClassifyBindSourceUnrecognisedFile(t *testing.T) {
	// A plain file that is neither image nor archive (no explicit option)
	// falls back to a plain dir bind the engine can surface a clear error for.
	dir := t.TempDir()
	fn := filepath.Join(dir, "blob")
	require.NoError(t, os.WriteFile(fn, []byte("not an image\n"), 0o600))
	bp := &apptainerConfig.BindPath{
		Source:      fn,
		Destination: "/blob",
		Options:     map[string]*apptainerConfig.BindOption{},
	}
	got, err := classifyBindSource(*bp)
	require.NoError(t, err)
	assert.Equal(t, sandboxConfig.BindingKindDir, got.Kind)
}

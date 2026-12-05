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
	"testing"

	"github.com/stretchr/testify/assert"
)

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

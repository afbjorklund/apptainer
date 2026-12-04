// Copyright (c) Contributors to the Apptainer project, established as
//   Apptainer a Series of LF Projects LLC.
//   For website terms of use, trademark policy, privacy policy and other
//   project policies see https://lfprojects.org/policies
// Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
// This software is licensed under a 3-clause BSD license. Please consult the
// LICENSE.md file distributed with the sources of this project regarding your
// rights to use or distribute this software.

//go:build !sandbox_engine

package sandbox

import (
	"context"

	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
)

// Exec is the entry point for launching a SIF image inside a microsandbox.
// This build was configured without the sandbox (microVM) engine, so any
// request is refused with a clear error.
func Exec(_ context.Context, _ *config.Config) (int, error) {
	return 1, errNotBuilt
}

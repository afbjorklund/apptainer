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
	"context"

	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"

	// The microsandbox SDK is this engine's runtime dependency. It is blank
	// imported here (behind the sandbox_engine tag) so it is a first-party,
	// tag-gated dependency of Apptainer; the concrete CreateSandbox / Exec /
	// teardown calls land once Phases 2-4 implement the runtime.
	_ "github.com/superradcompany/microsandbox/sdk/go"
)

// Exec is the entry point for launching a SIF image inside a microsandbox.
//
// Phase 1 registers the engine and its configuration path end-to-end. The
// actual microsandbox creation and in-guest command execution is implemented
// incrementally in Phases 2-4, so for now this returns a clean "not yet
// implemented" error that lets the pipeline be exercised.
func Exec(_ context.Context, _ *config.Config) (int, error) {
	return 1, errNotImplemented
}

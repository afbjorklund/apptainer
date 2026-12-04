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

import "errors"

// errNotImplemented is returned by the sandbox engine in the Phase 1 stub
// until the microsandbox creation and in-guest command run are implemented.
var errNotImplemented = errors.New("the sandbox (microVM) engine is being implemented and is not yet capable of launching an image")

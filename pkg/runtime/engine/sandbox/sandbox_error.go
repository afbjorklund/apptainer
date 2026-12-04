// Copyright (c) Contributors to the Apptainer project, established as
//   Apptainer a Series of LF Projects LLC.
//   For website terms of use, trademark policy, privacy policy and other
//   project policies see https://lfprojects.org/policies
// Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
// This software is licensed under a 3-clause BSD license. Please consult the
// LICENSE.md file distributed with the sources of this project regarding your
// rights to use or distribute this software.

package sandbox

import "errors"

// errNotBuilt is returned when --sandbox is requested of a build that was
// configured without the sandbox (microVM) engine.
var errNotBuilt = errors.New("this Apptainer build was configured without the sandbox (microVM) engine; rebuild with the sandbox_engine build tag, or run without --sandbox to use the user namespace engine")

// Copyright (c) Contributors to the Apptainer project, established as
//   Apptainer a Series of LF Projects LLC.
//   For website terms of use, trademark policy, privacy policy and other
//   project policies see https://lfprojects.org/policies
// Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
// This software is licensed under a 3-clause BSD license. Please consult the
// LICENSE.md file distributed with the sources of this project regarding your
// rights to use or distribute this software.

package sandbox

import (
	"fmt"

	"github.com/apptainer/apptainer/internal/pkg/util/user"
	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
)

// CallerFromHost resolves the host's current user (via the apptainer user
// lookup, which works for both static and dynamic builds) into a
// *config.GuestUser. This is apptainer's identity model: the host's
// /etc/passwd is the source of truth for who the guest runs as.
func CallerFromHost() (*config.GuestUser, error) {
	u, err := user.CurrentOriginal()
	if err != nil {
		return nil, fmt.Errorf("while looking up the current user: %w", err)
	}
	return &config.GuestUser{
		Name:  u.Name,
		UID:   u.UID,
		GID:   u.GID,
		Gecos: u.Gecos,
		Dir:   u.Dir,
		Shell: u.Shell,
	}, nil
}

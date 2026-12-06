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
	"fmt"

	apptainerImage "github.com/apptainer/apptainer/pkg/image"
)

// resolveSquashfsOffset returns the byte offset of the SIF's squashfs rootfs
// partition inside the SIF file at path. It uses the public pkg/image API to
// inspect the SIF descriptor without extracting any content. The offset is the
// value squashfuse's "-o offset=N" option needs.
func resolveSquashfsOffset(path string) (uint64, error) {
	img, err := apptainerImage.Init(path, false, true)
	if err != nil {
		return 0, fmt.Errorf("while opening SIF %q: %w", path, err)
	}
	defer img.File.Close()

	part, err := img.GetRootFsPartition()
	if err != nil {
		return 0, fmt.Errorf("while finding the SIF rootfs partition: %w", err)
	}
	if part.Type != apptainerImage.SQUASHFS {
		return 0, fmt.Errorf("sandbox engine requires a SIF with a squashfs rootfs, but the image's format is not squashfs")
	}
	return part.Offset, nil
}

// shellSingleQuote wraps s in single quotes for a POSIX sh script, escaping any
// embedded single quotes so the resulting string is a single, safe word.
func shellSingleQuote(s string) string {
	const esc = `'\''` // close quote, escaped quote, open quote
	var b []byte
	b = append(b, '\'')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' {
			b = append(b, esc...)
		} else {
			b = append(b, c)
		}
	}
	b = append(b, '\'')
	return string(b)
}

// actionShellString builds the in-guest command line that runs cmd. The caller
// (actionInner) has already cd'd to the action's initial working directory, so
// no cd is issued here. Each argument is single-quoted so it survives sh
// parsing in `su -c`; `exec` replaces the inner shell so the guest exit code
// propagates to the engine.
func actionShellString(cmd []string) string {
	out := "exec "
	for _, a := range cmd {
		out += shellSingleQuote(a) + " "
	}
	return out
}

// apptainerEnv is the shell statement the engine injects into every in-guest
// action so the workload sees its Apptainer identity. It is an export (not a
// bare prefix assignment, which POSIX sh would drop in a standalone statement)
// mirroring apptainer's APPTAINER_* convention.
const apptainerEnv = "export APPTAINER_RUNTIME=sandbox APPTAINER_ENGINE=apptainer-sandbox"

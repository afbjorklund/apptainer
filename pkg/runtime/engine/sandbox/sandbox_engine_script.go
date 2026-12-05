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

import "strconv"

// buildEngineScript assembles the in-guest POSIX sh script that composes the
// SIF's read-only content into a writable root and runs the requested action
// as the target user.
//
//   - user:   optional user name/uid from --user; when empty the engine
//     selects the SIF's first non-root user with a valid shell, and only then
//     falls back to root (if the SIF has no non-root entry at all).
//   - action: the guest command, e.g. [/.singularity.d/actions/run, <args>].
//   - offset: byte offset of the SIF squashfs partition (squashfuse -o offset).
//
// Quoting: the inner program (passed to `su -c`, run by a second sh) single-
// quotes each action argument so they are literal. `su -c`'s argument must
// survive two levels of shell parsing, so the whole inner program is escaped
// again for the outer sh that parses this script.
func buildEngineScript(user string, action []string, offset uint64) string {
	// Inner program, as the second sh (inside su -c) must see it: the env
	// export, a cd to the merged root, then the single-quoted command.
	inner := apptainerEnv
	if len(action) > 0 {
		inner += "; " + actionShellString(action)
	}

	suLine := "exec chroot /merged su -s /bin/sh \"$USER_ROW\" -c " + shellSingleQuote(inner)
	// overlay(8) is mounted with the fstype and the source being the same
	// word, so the dupword linter is a false positive on this line.
	overlayLine := "mount -t overlay overlay -o lowerdir=/squash,upperdir=/up,workdir=/wk /merged || exit 96" //nolint:dupword

	return `
 set -u
 # A production base image ships squashfuse; this is a no-op there. Needed only
 # when booting a bare default base so the path still works.
 command -v squashfuse >/dev/null 2>&1 || apk add --no-cache squashfuse >/dev/null 2>&1 || true

 mkdir -p /squash /up /wk /merged

 # Mount the SIF squashfs partition over the virtiofs file, detaching the
 # daemon from the exec stdio so the process stream closes when this exits.
 squashfuse -o offset=` + strconv.FormatUint(offset, 10) + `,uid=0,gid=0 -f /sif.img /squash </dev/null >/sf.log 2>&1 &
 SFPID=$!
 # Wait for a real SIF file (not an empty dir) to become readable; an empty-dir
 # 'ls /squash' check succeeds before FUSE attaches, so test for a known path.
 ready=
 for _ in $(seq 1 50); do
	if [ -e /squash/etc/passwd ]; then ready=1; break; fi
	if [ -e /squash/bin ] || [ -e /squash/usr ]; then ready=1; break; fi
	if ! kill -0 "$SFPID" 2>/dev/null; then cat /sf.log 2>/dev/null; exit 95; fi
	sleep 0.2
 done
 [ -n "$ready" ] || { cat /sf.log 2>/dev/null; exit 95; }

 # Compose the writable root.
 ` + overlayLine + `

 # Select the target user (empty --user lets the SIF's non-root choice win).
 USER_ROW=` + shellSingleQuote(user) + `
 if [ -z "$USER_ROW" ]; then
	USER_ROW=$(awk -F: '$3 >= 1000 && $1 !~ /^#/ && $7 ~ /sh$/ {print $1; exit}' /merged/etc/passwd)
 fi
 if [ -z "$USER_ROW" ]; then
	USER_ROW=$(awk -F: '$3 > 0 && $1 !~ /^#/ {print $1; exit}' /merged/etc/passwd)
 fi
 if [ -z "$USER_ROW" ]; then
	USER_ROW=root
	echo "WARNING: no non-root user in image; running as root" >&2
 fi

 ` + suLine + `
 `
}

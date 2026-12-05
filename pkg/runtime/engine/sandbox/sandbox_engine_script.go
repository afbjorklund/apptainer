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
	"strconv"
	"strings"

	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
)

// shellActionPath is the in-image action script that `apptainer shell` maps
// to; the engine distinguishes it from run/exec/test by starting the caller's
// login shell instead of running the image's action script.
const shellActionPath = "/.singularity.d/actions/shell"

// bindMount describes an explicit host→guest directory bind. Src is the guest
// path the host dir is virtiofs-bound at (via msb.WithMounts); Dst is the path
// under the merged root it is bind-mounted into; RO marks a read-only bind.
type bindMount struct {
	// Src is the guest path of the virtiofs bind of the host dir.
	Src string
	// Dst is the destination path under the merged root.
	Dst string
	// RO mounts the bind read-only.
	RO bool
}

// engineScriptParams carries everything the in-guest engine script needs.
type engineScriptParams struct {
	// Caller is the identity the action runs as (the host's current user).
	Caller *config.GuestUser
	// Action is the in-guest command to run. Empty (or first entry =
	// shellActionPath) means interactive shell.
	Action []string
	// Offset is the SIF squashfs partition byte offset (squashfuse offset).
	Offset uint64
	// Binds are the virtiofs directory binds (caller's home when shared, and
	// any -B/--bind entry) to mount into the merged root.
	Binds []bindMount
	// Cwd is the initial working directory under the merge root the action
	// starts in (the host cwd, or the caller's home under --contain); the
	// script falls back to the caller's home then "/" if it does not exist.
	Cwd string
	// Contain matches the container engine's --contain (empty home and tmp).
	Contain bool
}

// isShellAction reports whether the requested action is the interactive
// shell (as opposed to run/exec/test).
func isShellAction(action []string) bool {
	return len(action) == 0 || action[0] == shellActionPath
}

// buildEngineScript assembles the in-guest POSIX sh script that composes the
// SIF's read-only content into a writable root and runs the requested action
// as the caller.
//
// apptainer's identity model: the host's /etc/passwd is the source of truth.
// The caller is always known (the host current user). The engine patches the
// guest's /etc/passwd and /etc/group with the caller's row
// (replace-or-append) and su's to the caller. It never defaults to root, and
// never selects a user out of the image.
//
// In-guest steps (Phase 2 composition, unchanged):
//
//  1. squashfuse the SIF squashfs partition over the read-only bind.
//  2. overlay it (lower) with the runtime's writable ext4 upper.
//  3. patch the caller's /etc/passwd and /etc/group rows.
//  4. bind the caller's host home into the merged root (when provided).
//  5. chroot into the merged root and su to the caller (shell or action).
func buildEngineScript(p engineScriptParams) string {
	q := shellSingleQuote

	// Export the caller's identity (used by the awk patches and the launch
	// tails). apptainer's APPTAINER_* identity is set by each launch inner
	// command, not here.
	identity :=
		"export CALLER_NAME=" + q(p.Caller.Name) +
			" CALLER_UID=" + strconv.FormatUint(uint64(p.Caller.UID), 10) +
			" CALLER_GID=" + strconv.FormatUint(uint64(p.Caller.GID), 10) +
			" CALLER_GECOS=" + q(p.Caller.Gecos) +
			" CALLER_SHELL=" + q(p.Caller.Shell) +
			" CALLER_HOME=" + q(p.Caller.Dir)

	// Patch /etc/passwd: replace the row whose uid matches, else append.
	passwdPatch := `awk -F: -v OFS=: -v u="$CALLER_NAME" -v uid="$CALLER_UID" -v gid="$CALLER_GID" -v gecos="$CALLER_GECOS" -v home="$CALLER_HOME" -v shell="$CALLER_SHELL" '
	  $3==uid { print u, "x", uid, gid, gecos, home, shell; seen=1; next }
	  { print }
	  END { if (!seen) print u, "x", uid, gid, gecos, home, shell }
	' /merged/etc/passwd > /tmp/.apptainer_passwd
	cmp -s /tmp/.apptainer_passwd /merged/etc/passwd || cat /tmp/.apptainer_passwd > /merged/etc/passwd || exit 94
	rm -f /tmp/.apptainer_passwd`

	// Patch /etc/group for the caller's primary group (replace-or-append).
	groupPatch := `awk -F: -v OFS=: -v u="$CALLER_NAME" -v gid="$CALLER_GID" '
	  $3==gid { print u, "x", gid, ""; seen=1; next }
	  { print }
	  END { if (!seen) print u, "x", gid, "" }
	' /merged/etc/group > /tmp/.apptainer_group
	cmp -s /tmp/.apptainer_group /merged/etc/group || cat /tmp/.apptainer_group > /merged/etc/group || exit 94
	rm -f /tmp/.apptainer_group`

	// Ensure the caller's home directory exists in the merged root and is
	// owned by the caller (the shell must land in a real home even under
	// --contain). A shared host-home bind (in Binds) is mounted over it by
	// the binds block below.
	homeLine := ""
	if p.Caller.Dir != "" && p.Caller.Dir != "/" {
		ud := strconv.FormatUint(uint64(p.Caller.UID), 10)
		gd := strconv.FormatUint(uint64(p.Caller.GID), 10)
		qd := q("/merged" + p.Caller.Dir)
		homeLine = "mkdir -p " + qd + "\n" +
			"chown " + ud + ":" + gd + " " + qd + " 2>/dev/null || true\n"
	}

	// Mount every virtiofs directory bind into the merged root: the
	// caller's shared host home and each -B/--bind path.
	bindsLine := ""
	for _, b := range p.Binds {
		bindsLine += bindMountCommand(b)
	}

	// --contain: the container engine empties home and tmp; the SIF's /tmp is
	// read-only in the overlay lower, so shadow it (and /var/tmp) with fresh
	// tmpfs owned by the caller.
	containLine := ""
	if p.Contain {
		ud := strconv.FormatUint(uint64(p.Caller.UID), 10)
		gd := strconv.FormatUint(uint64(p.Caller.GID), 10)
		containLine =
			"mkdir -p /merged/tmp /merged/var/tmp\n" +
				"mount -t tmpfs tmpfs /merged/tmp 2>/dev/null || true\n" +
				"mount -t tmpfs tmpfs /merged/var/tmp 2>/dev/null || true\n" +
				"chown " + ud + ":" + gd + " /merged/tmp /merged/var/tmp 2>/dev/null || true\n"
	}

	// The action's initial working directory under the merged root: the host
	// cwd when it exists in the guest, else the caller's home, else "/".
	// (Matches the container engine's cwd -> home -> / fallback.)
	cwdTarget := p.Cwd

	// Bash prompt pin: bash re-reads its profile and resets PS1 after an
	// exec, so the container engine pins PS1 through PROMPT_COMMAND
	// (action_script.sh). This only affects bash; plain sh (busybox) honors
	// the inherited PS1 directly and has no PROMPT_COMMAND.
	const promptPin = `if [ -z "${PROMPT_COMMAND:-}" ]; then export PROMPT_COMMAND="PS1=\"${PS1}\"; unset PROMPT_COMMAND"; fi`

	// Shell action: start the caller's shell in the cwd (home under
	// --contain). The shell is resolved by the outer (root) shell from the
	// (patched) image /etc/passwd (falling back to /bin/sh) and passed to
	// the inner command as the positional $0 — this avoids relying on `su`
	// preserving parent env, which busybox `su` does not.
	shellInner :=
		"cd " + q(cwdTarget) + " 2>/dev/null || cd ${HOME:-/} 2>/dev/null || cd /; " +
			`export PS1="Apptainer> "; ` + promptPin + `; exec "$0"`
	shellTail :=
		"USER_SHELL=$(awk -F: -v uid=\"$CALLER_UID\" '$3==uid { print $7; exit }' /merged/etc/passwd)\n" +
			"if [ -z \"$USER_SHELL\" ] || ! command -v \"$USER_SHELL\" >/dev/null 2>&1; then\n" +
			"  USER_SHELL=/bin/sh\n" +
			"fi\n" +
			"exec chroot /merged su \"$CALLER_NAME\" -s \"$USER_SHELL\" -c " +
			shellSingleQuote(shellInner) + ` "$USER_SHELL"`

	// run / exec / test: run the actual command (the action script) as the
	// caller. Matches the container engine's action_script.sh, which sets
	// PS1="Apptainer> " (only if not already set) and pins it through
	// PROMPT_COMMAND before dispatching to the action, so any shell the
	// action starts (e.g. `run`/`exec` shelling out) keeps that prompt.
	actionInner :=
		"cd " + q(cwdTarget) +
			` 2>/dev/null || cd ${HOME:-/} 2>/dev/null || cd /; ` +
			apptainerEnv + `; ` +
			`if [ -z "${PS1:-}" ]; then export PS1="Apptainer> "; fi; ` +
			promptPin + "; " +
			actionShellString(p.Action)
	actionTail :=
		`exec chroot /merged su "$CALLER_NAME" -s /bin/sh -c ` + shellSingleQuote(actionInner)

	tail := actionTail
	if isShellAction(p.Action) {
		tail = shellTail
	}

	return strings.Join([]string{
		"set -u",
		identity,
		"",
		"# A production base image ships squashfuse; this is a no-op there.",
		"command -v squashfuse >/dev/null 2>&1 || apk add --no-cache squashfuse >/dev/null 2>&1 || true",
		"",
		"mkdir -p /squash /up /wk /merged",
		"",
		"# Mount the SIF squashfs partition over the virtiofs file.",
		"squashfuse -o offset=" + strconv.FormatUint(p.Offset, 10) +
			",uid=0,gid=0 -f /sif.img /squash </dev/null >/sf.log 2>&1 &",
		"SFPID=$!",
		"# Wait for a real SIF mount to become readable; the empty-dir check",
		"# succeeds before FUSE attaches, so test for a known path.",
		"ready=",
		"for _ in $(seq 1 50); do",
		"\tif [ -e /squash/etc/passwd ]; then ready=1; break; fi",
		"\tif [ -e /squash/bin ] || [ -e /squash/usr ]; then ready=1; break; fi",
		"\tif ! kill -0 \"$SFPID\" 2>/dev/null; then cat /sf.log 2>/dev/null; exit 95; fi",
		"\tsleep 0.2",
		"done",
		"[ -n \"$ready\" ] || { cat /sf.log 2>/dev/null; exit 95; }",
		"",
		"# Compose the writable root. (overlay(8) uses one word for the fstype",
		"# and the source, so the dupword linter is a false positive.)",
		"mount -t overlay overlay -o lowerdir=/squash,upperdir=/up,workdir=/wk /merged || exit 96",
		"",
		"# The SIF's /dev is an empty placeholder. Bind the VM's real /dev over",
		"# it so the guest has working device nodes (the caller is non-root and",
		"# cannot mknod). This must happen as root, before su'ing to the caller.",
		"mount --bind /dev /merged/dev 2>/dev/null || { mkdir -p /merged/dev && mount --bind /dev /merged/dev; }",
		"",
		"# Patch the caller's identity into /etc/passwd and /etc/group",
		"# (replace-or-append; host identity wins).",
		passwdPatch,
		groupPatch,
		homeLine,
		bindsLine,
		containLine,
		"",
		"# Run the requested workload as the caller.",
		tail,
	}, "\n") + "\n"
}

// bindMountCommand is the POSIX sh statement that bind-mounts one virtiofs
// directory bind (b.Src) into the merged root at its destination (b.Dst).
// The destination is created first (required to bind onto a new dir) and
// mounted read-only when requested. A failure is non-fatal (a missing host
// dir is a no-op for that bind).
func bindMountCommand(b bindMount) string {
	dst := "/merged" + b.Dst
	line := "mkdir -p " + shellSingleQuote(dst) + " 2>/dev/null || true\n"
	ro := ""
	if b.RO {
		ro = ",ro"
	}
	line += "mount --bind" + ro + " " + shellSingleQuote(b.Src) + " " + shellSingleQuote(dst) + " 2>/dev/null || true\n"
	return line
}

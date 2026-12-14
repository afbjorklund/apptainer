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

// bindMount describes one explicit host→guest bind. IsFileBind distinguishes
// the two materialisation strategies:
//
//   - false: a plain host directory, virtiofs-bound at Src and
//     `mount --bind`-ed into the merged root at Dst.
//   - true:  an image-src / archive-src source (a file), virtiofs-bound at
//     Src, FUSE-mounted in-guest at a deterministic mountpoint (squashfuse /
//     fuse2fs / a FUSE archiver), then mountpoint+SubPath bind-mounted into
//     the merged root at Dst.
type bindMount struct {
	// IsFileBind marks an image-src / archive-src (file) source.
	IsFileBind bool
	// Src is the guest path the host source is virtiofs-bound at: a directory
	// for plain dir binds, a file for FUSE image / archive binds.
	Src string
	// Dst is the destination path under the merged root.
	Dst string
	// RO mounts the bind read-only.
	RO bool
	// FSType names the in-guest FUSE filesystem: "squashfs", "ext3", or
	// "archive". Empty for a plain dir bind.
	FSType string
	// Offset is the superblock offset within the source file (squashfuse /
	// fuse2fs -o offset=N); non-zero for a SIF data partition, 0 for a
	// standalone image. Ignored for archives.
	Offset uint64
	// SubPath is the path inside the source to mount. "/" (or empty) means
	// the whole source; a real path for `image-src=`/`archive-src=`.
	SubPath string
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
	// HelperPath is the guest path of the setuid helper binary (chroot +
	// setuid + exec) bind-mounted into the VM, e.g. "/helper". The engine
	// resolves it on the host and passes the guest mount point here.
	HelperPath string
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
// guest's /etc/passwd and /etc/group with the caller's row (replace-or-append)
// and drops to the caller with a small setuid helper (chroot + setgid +
// setuid + exec), mirroring the container engine's starter. It never defaults
// to root, and never selects a user out of the image.
//
// In-guest steps (Phase 2 composition, unchanged):
//
//  1. squashfuse the SIF squashfs partition over the read-only bind.
//  2. overlay it (lower) with the runtime's writable ext4 upper.
//  3. patch the caller's /etc/passwd and /etc/group rows.
//  4. bind the caller's host home into the merged root (when provided).
//  5. run the action via the /helper setuid binary (chroot + privilege drop),
//     so the SIF image need not ship a working `su`, `setpriv`, or PAM.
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

	// The setuid helper (chroot + setgid + setuid + exec) is bind-mounted into
	// the VM by the engine (parent dir as a virtiofs dir mount, so the file is
	// executable). It does the privilege drop from the VM userland, so the SIF
	// image need not ship a working `su`, `setpriv`, or PAM stack — only the
	// command itself (and its interpreter, if a script). p.HelperPath is the
	// guest path the engine resolved; the default is the standard install
	// location in case it was not set.
	helperPath := p.HelperPath
	if helperPath == "" {
		helperPath = "/apptainer-bin/sandbox-helper"
	}
	uidStr := strconv.FormatUint(uint64(p.Caller.UID), 10)
	gidStr := strconv.FormatUint(uint64(p.Caller.GID), 10)

	// The caller's home inside the guest (used for the WORKDIR fallback and
	// the exported HOME); "/" when the caller has no real home.
	home := p.Caller.Dir
	if home == "" || home == "/" {
		home = "/"
	}

	// WORKDIR is the in-root working directory the action starts in: the host
	// cwd when it exists in the guest, else the caller's home, else "/". The
	// existence tests are made against the merged root (outside the chroot);
	// the value passed to the helper is the path inside it.
	workdirExpr :=
		"WORKDIR=" + q(cwdTarget) + "\n" +
			"[ -d " + q("/merged"+p.Cwd) + " ] || WORKDIR=" + q(home) + "\n" +
			"[ -d " + q("/merged"+home) + " ] || WORKDIR=/\n"

	// Export the caller's identity environment for the target process (the
	// helper inherits it and the final execvp preserves it), and pin the
	// prompt. The target shell (bash) re-reads its profile and resets PS1, so
	// the prompt is re-asserted through PROMPT_COMMAND.
	identityEnv :=
		"export HOME=" + q(home) + " USER=\"$CALLER_NAME\" LOGNAME=\"$CALLER_NAME\"\n" +
			`export PS1="Apptainer> "; ` + promptPin + "\n"

	// Shell action: start the caller's login shell (interactive). The shell is
	// resolved from the (patched) image /etc/passwd, verified to exist in the
	// image, falling back to /bin/sh. The helper execs it directly with the
	// inherited (TTY) stdin/stdout.
	shellTail :=
		"USER_SHELL=$(awk -F: -v uid=\"$CALLER_UID\" '$3==uid { print $7; exit }' /merged/etc/passwd)\n" +
			"if [ -z \"$USER_SHELL\" ] || [ ! -x \"/merged$USER_SHELL\" ]; then\n" +
			"  USER_SHELL=/bin/sh\n" +
			"fi\n" +
			workdirExpr +
			identityEnv +
			"exec \"$HELPER\" /merged " + uidStr + " " + gidStr + " \"$WORKDIR\" \"$USER_SHELL\"\n"

	// run / exec / test: run the image's action script as the caller, in the
	// image's /bin/sh (which must exist for the image to be runnable at all).
	// The env (APPTAINER_*, PS1, PROMPT_COMMAND, HOME) is inherited through
	// the helper's execvp, so any shell the action starts keeps it.
	actionTail :=
		workdirExpr +
			identityEnv +
			apptainerEnv + "\n" +
			"exec \"$HELPER\" /merged " + uidStr + " " + gidStr + " \"$WORKDIR\" /bin/sh -c " +
			shellSingleQuote(actionShellString(p.Action)) + "\n"

	tail := actionTail
	if isShellAction(p.Action) {
		tail = shellTail
	}

	// The helper is delivered as a read-only virtiofs bind. The VM-root kernel
	// will not execute files that live on virtiofs, so we copy the (static,
	// ~85 KiB) helper onto the native, writable root disk and exec that copy.
	// This keeps the SIF image out of the loop entirely: the image supplies
	// only the command to run (and its interpreter), never the privilege-drop
	// binary.
	const nativeHelper = "/.apptainer/helper"
	helperGuard :=
		"mkdir -p /.apptainer 2>/dev/null || true\n" +
			"HELPER=" + q(nativeHelper) + "\n" +
			"if [ ! -x \"$HELPER\" ]; then\n" +
			"  if ! { cp " + q(helperPath) + " \"$HELPER\" && chmod 0755 \"$HELPER\"; } 2>/dev/null; then\n" +
			"    echo 'apptainer-sandbox: setuid helper " + helperPath + " is missing or unreadable; rebuild and reinstall apptainer' >&2\n" +
			"    exit 1\n" +
			"  fi\n" +
			"fi\n" +
			"export HELPER\n"

	// Debug hook (host-gated via the APPTAINER_SANDBOX_DEBUG env var, passed
	// into the guest exec with WithExecEnv): dump the caller's identity, the
	// helper presence, and the caller's /etc/passwd + /etc/group rows to
	// stderr before the final exec. A no-op on normal runs.
	const debugHook = `if [ -n "${APPTAINER_SANDBOX_DEBUG:-}" ]; then
  {
    echo "=== apptainer-sandbox debug: caller=$CALLER_NAME uid=$CALLER_UID gid=$CALLER_GID shell=$CALLER_SHELL home=$CALLER_HOME"
    echo "=== running uid/gid: $(id 2>&1)"
    echo "=== helper ($HELPER):"
    ls -l "$HELPER" 2>&1 || echo "(missing)"
    echo "=== $HELPER (expect usage error if it runs):"
    "$HELPER" 2>&1 | head -1; echo "helper-exec-exit=$?"
    echo "=== /merged/etc/passwd row for $CALLER_NAME:"
    grep "^$CALLER_NAME:" /merged/etc/passwd 2>/dev/null || echo "(no row)"
    echo "=== /merged/etc/group row for gid $CALLER_GID:"
    awk -F: -v g="$CALLER_GID" '$3==g' /merged/etc/group 2>/dev/null || echo "(no row)"
    echo "=== mount flags:"
    grep -E "apptainer-bin|/merged|/squash|/sif" /proc/mounts 2>/dev/null
  } >&2
fi`

	return strings.Join([]string{
		"set -u",
		identity,
		"",
		"# A production base image ships squashfuse; this is a no-op there. The",
		"# privilege drop is done by the /helper binary (bind-mounted by the",
		"# engine), so the image's own user-switching tools and PAM are unused.",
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
		"# cannot mknod). This must happen as root, before the helper drops",
		"# privileges.",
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
		"# Verify the setuid helper is present before we need it.",
		helperGuard,
		"",
		debugHook,
		"",
		"# Run the requested workload as the caller.",
		tail,
	}, "\n") + "\n"
}

// bindMountCommand emits the POSIX sh statements that deliver one bind into the
// merged root. A plain directory bind (IsFileBind false) is a `mount --bind`
// of the virtiofs dir into the merge root. An image-src / archive-src bind
// (IsFileBind true) FUSE-mounts the source file at a deterministic mountpoint,
// then bind-mounts the requested sub-path into the merge root.
//
// A bind failure is non-fatal (matches the Phase 4 home-bind): one malformed
// source must not abort the rest of the container.
func bindMountCommand(b bindMount) string {
	if !b.IsFileBind {
		return plainBindCommand(b)
	}
	tool := fuseToolFor(b.FSType)
	if tool == "" {
		return plainBindCommand(b)
	}
	return fuseBindBlock(b, tool)
}

// plainBindCommand bind-mounts a virtiofs dir b.Src into the merge root at b.Dst.
func plainBindCommand(b bindMount) string {
	dst := shellSingleQuote("/merged" + b.Dst)
	ro := ""
	if b.RO {
		ro = ",ro"
	}
	return "mkdir -p " + dst + " 2>/dev/null || true\n" +
		"mount --bind" + ro + " " + shellSingleQuote(b.Src) + " " + dst + " 2>/dev/null || true\n"
}

// fuseBindBlock FUSE-mounts b.Src into a deterministic mountpoint under /binds,
// then bind-mounts the requested sub-path into the merge root at b.Dst.
//
// The FUSE tool foregrounds with -f (squashfuse/fuse2fs); archivemount-ng
// daemonises on its own. Either way the launch is backgrounded and we poll
// for the mountpoint to populate before the bind.
func fuseBindBlock(b bindMount, tool string) string {
	// A deterministic, collision-free mountpoint derived from the guest Src.
	at := "/binds/" + strings.TrimPrefix(b.Src, "/")
	if strings.ContainsAny(at, "' ") {
		// Rare but keep it safe: never shell-inject via a path with space/quote.
		at = "/binds/bind-" + strconv.Itoa(int(len(at))) + "-" + strconv.Itoa(len(tool))
	}
	// The final bind source: the mountpoint plus the requested sub-path.
	sub := b.SubPath
	if sub == "" {
		sub = "/"
	}
	stripped := strings.TrimPrefix(sub, "/")
	var bindSrc string
	if stripped == "" {
		bindSrc = at
	} else {
		bindSrc = at + "/" + stripped
	}
	// squashfs and archives are read-only by nature (apptainer model: squashfs
	// image-src and archive-src are always ro); ext3 honours the user's ro/rw.
	roOpt := ""
	if b.RO || b.FSType == "archive" || b.FSType == "squashfs" {
		roOpt = ",ro"
	}

	// Launch the FUSE tool per its CLI conventions: squashfuse and fuse2fs
	// take `-o <opts>` then `-f` (stay foreground) then `<src> <dst>`; we
	// shell-background them here. archivemount takes `<src> <dst>` then `-o`.
	var launch []string
	launch = append(launch, tool)
	switch b.FSType {
	case "squashfs":
		if b.Offset > 0 {
			launch = append(launch, "-o", "offset="+strconv.FormatUint(b.Offset, 10))
		}
	case "ext3":
		if b.RO {
			launch = append(launch, "-o", "ro")
		}
	case "archive":
		launch = append(launch, "-o", "readonly")
	}
	if b.FSType == "squashfs" || b.FSType == "ext3" {
		launch = append(launch, "-f")
	}
	launch = append(launch, shellSingleQuote(b.Src), shellSingleQuote(at))

	lines := []string{
		"# FUSE-bind " + tool + ": " + b.Src + " -> " + at,
		"command -v " + tool + " >/dev/null 2>&1 || apk add --no-cache " + tool + " >/dev/null 2>&1 || true",
		"if command -v " + tool + " >/dev/null 2>&1; then",
		"\tmkdir -p " + shellSingleQuote(at) + " 2>/dev/null || true",
		"\t" + strings.Join(launch, " ") + " </dev/null >/dev/null 2>&1 &",
		"# Poll up to ~5 s for the FUSE mountpoint to expose its tree (the",
		"# mount attaches asynchronously after the process forks).",
		"for _ in $(seq 1 25); do",
		"\tif [ -n \"$(ls -A " + at + " 2>/dev/null)\" ]; then break; fi",
		"\tsleep 0.2",
		"done",
		"fi",
		"mkdir -p " + shellSingleQuote("/merged"+b.Dst) + " 2>/dev/null || true",
		"if [ -d " + shellSingleQuote(bindSrc) + " ]; then",
		"\tmount --bind" + roOpt + " " + shellSingleQuote(bindSrc) + " " + shellSingleQuote("/merged"+b.Dst) + " 2>/dev/null || true",
		"fi",
	}
	return strings.Join(lines, "\n") + "\n"
}

// fuseToolFor maps the FSType set to the Alpine FUSE tool name used in the
// guest. squashfuse / fuse2fs are in the Alpine community repo; archivemount
// ships with apptainer (bundled) and is added by the base image — the script
// is best-effort `apk add` and skips the bind if the tool is unavailable.
func fuseToolFor(fstype string) string {
	switch fstype {
	case "squashfs":
		return "squashfuse"
	case "ext3":
		return "fuse2fs"
	case "archive":
		return "archivemount"
	default:
		return ""
	}
}

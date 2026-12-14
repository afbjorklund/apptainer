// Copyright (c) Contributors to the Apptainer project, established as
//   Apptainer a Series of LF Projects LLC.
//   For website terms of use, trademark policy, privacy policy and other
//   project policies see https://lfprojects.org/policies
// Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
// This software is licensed under a 3-clause BSD license. Please consult the
// LICENSE.md file distributed with the sources of this project regarding your
// rights to use or distribute this software.

// Package config holds the build-agnostic configuration for the sandbox
// (microVM) runtime engine. It is the public API used to describe launching a
// SIF image inside a microsandbox, and deliberately does not depend on the
// microsandbox SDK so that it can be referenced by the CLI and launcher in any
// build, tagged or not.
package config

import (
	"time"
)

// Name of the sandbox runtime engine.
const Name = "sandbox"

// Defaults for the microsandbox resources. They mirror the values requested in
// SANDBOX_PLAN.md: 1 CPU and a 1 GiB memory floor (clearing the 512 MiB
// libkrun default that OOMs real runscripts), and a 2 GiB writable root disk.
const (
	// DefaultCPUs is the number of vCPUs a sandbox is started with.
	DefaultCPUs = 1
	// DefaultMemMiB is the sandbox memory reservation, in mebibytes.
	DefaultMemMiB = 1024
	// DefaultUpperMiB is the writable root disk reservation, in mebibytes.
	DefaultUpperMiB = 2048
	// DefaultBaseImage is the small base (boot) image the microVM boots from.
	// It provides the shell, squashfuse, and the in-guest overlay/chroot
	// tooling used to compose the SIF's read-only content into a writable
	// root. Production builds bundle a pre-built image (no runtime download);
	// this default pulls a small base and installs what it needs at first use.
	DefaultBaseImage = "alpine:3.25"
	// FlatRootMinMiB is the microsandbox minimum size (MiB) for a flat ext4
	// root disk; requests below it are rejected by the runtime.
	FlatRootMinMiB = 256
)

// Config describes how a SIF image should be launched inside a microsandbox.
// It is passed, by value, to the sandbox engine for execution.
type Config struct {
	// Image is the host path of the SIF file to launch.
	Image string
	// Command is the full in-guest command to run, including the apptainer
	// action path (e.g. /.singularity.d/actions/run) and any user arguments.
	Command []string
	// Interactive marks that the guest command should run attached to a TTY
	// with standard input piped, as used for `shell`.
	Interactive bool

	// CPUs is the number of vCPUs to pass to the microsandbox.
	CPUs int
	// MemMiB is the memory reservation, in mebibytes.
	MemMiB int
	// UpperMiB is the writable root disk reservation, in mebibytes.
	UpperMiB int

	// Caller is the identity the guest command runs as. It mirrors the
	// calling host user (apptainer's identity model: the host's /etc/passwd
	// is the source of truth). The engine patches the guest's /etc/passwd
	// and /etc/group with this row and su's to it; it never selects a user
	// from the image, and never defaults to root.
	Caller *GuestUser

	// Env is the environment to set for the guest command.
	Env map[string]string
	// Labels are user supplied KEY=VAL metadata recorded on the sandbox.
	Labels map[string]string

	// BaseImage is the OCI reference (or prebuilt ext4 image) the microVM
	// boots from. It supplies the shell, squashfuse, and the in-guest
	// overlay/chroot tooling. Empty falls back to DefaultBaseImage.
	BaseImage string
	// NetworkPublic allows the base image to reach the public network. This is
	// only needed to (transiently) install tooling at first use; production
	// bundles a self-contained image and leaves this off.
	NetworkPublic bool

	// HelperPath is the host filesystem path of the setuid helper binary
	// (chroot + setgid + setuid + exec). The engine bind-mounts it into the
	// microVM as /helper so the engine script can call it. It is resolved on
	// the host by the launcher; empty means the engine should skip it (fall
	// back to in-image `su`).
	HelperPath string

	// NoHome disables mounting the caller's host home into the guest (the
	// --nohome behavior).
	NoHome bool
	// Contain starts the container with a minimal environment, including an
	// empty home (/tmp) (--contain / --containall behavior).
	Contain bool
	// Bindings are explicit host→guest binds (from -B/--bind), each delivered
	// into the guest and bind-mounted into the merged root. See Binding for
	// the supported source kinds (dir, image-src, archive-src).
	Bindings []Binding

	// Quiet suppresses sandbox-level log output.
	Quiet bool
	// Instance runs the sandbox detached, persisting it for later exec/stop.
	Instance bool
	// InstanceName is the apptainer instance name the sandbox is registered
	// under (non-empty only in instance mode). It drives the deterministic
	// sandbox name the engine re-attaches to.
	InstanceName string
	// RunscriptTimeout bounds the lifetime of the in-guest command. Zero
	// means the engine's default bounded launch is used.
	RunscriptTimeout time.Duration
}

// BindingKind selects how a bind source is materialised in the guest.
type BindingKind string

// Bind source kinds. The plain-dir kind is virtiofs-bound directly (Phase 4);
// the image-src and archive-src kinds are virtiofs file-binds that the in-guest
// engine FUSE-mounts (squashfuse / fuse2fs / a FUSE archiver) before the
// sub-path is bind-mounted into the merged root (Phase 5).
const (
	// BindingKindDir is a plain host directory bind.
	BindingKindDir BindingKind = "dir"
	// BindingKindImage is an image file bind (`image-src=`): a SIF data
	// partition or a standalone squashfs/ext3 file.
	BindingKindImage BindingKind = "image-src"
	// BindingKindArchive is an archive file bind (`archive-src=`): a tar or
	// compressed tar archive.
	BindingKindArchive BindingKind = "archive-src"
)

// Binding describes one explicit host→guest bind (a -B/--bind entry). The
// launcher classifies each source and sets Kind; the engine then chooses the
// mount strategy (virtiofs dir bind, or a FUSE image/archive mount).
type Binding struct {
	// Src is the host source: a directory (dir kind) or a file (image /
	// archive kind).
	Src string
	// Dst is the destination path under the guest merged root.
	Dst string
	// Readonly mounts the bind read-only into the guest.
	Readonly bool
	// Kind selects the materialisation strategy (dir / image-src /
	// archive-src). Empty is treated as a plain dir bind.
	Kind BindingKind
	// SubPath is the path inside an image/archive source to mount (dir kind:
	// empty; image/archive: the requested `image-src=`/`archive-src=` value,
	// defaulting to "/").
	SubPath string
	// Offset is the byte offset of the image data partition's superblock
	// within the source file (squashfuse -o offset=N / fuse2fs -o offset=N).
	// Non-zero for SIF data partitions, 0 for standalone images.
	Offset uint64
	// Fstype is the image partition filesystem ("squashfs" or "ext3") for the
	// in-guest FUSE tool selection, or "archive" for an archive bind.
	Fstype string
}

// GuestUser is the identity a guest command runs as.
type GuestUser struct {
	// Name is the user name.
	Name string
	// UID is the numeric user id.
	UID uint32
	// GID is the numeric primary group id.
	GID uint32
	// Gecos is the user's gecos field (ignored when writing the passwd
	// entry, but kept for completeness).
	Gecos string
	// Dir is the user's home directory on the host.
	Dir string
	// Shell is the user's login shell on the host.
	Shell string
}

// NewConfig returns a Config populated with the microsandbox resource
// defaults; the caller then overrides individual fields.
func NewConfig() *Config {
	return &Config{
		CPUs:     DefaultCPUs,
		MemMiB:   DefaultMemMiB,
		UpperMiB: DefaultUpperMiB,
		Env:      map[string]string{},
		Labels:   map[string]string{},
	}
}

// IsInteractive reports whether the configured launch is an interactive
// (TTY / shell) session.
func (c *Config) IsInteractive() bool {
	return c.Interactive
}

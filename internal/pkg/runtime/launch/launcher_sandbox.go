// Copyright (c) Contributors to the Apptainer project, established as
//   Apptainer a Series of LF Projects LLC.
//   For website terms of use, trademark policy, privacy policy and other
//   project policies see https://lfprojects.org/policies
// Copyright (c) 2025-2026, Apptainer, Inc. All rights reserved.
// This software is licensed under a 3-clause BSD license. Please consult the
// LICENSE.md file distributed with the sources of this project regarding your
// rights to use or distribute this software.

package launch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/apptainer/apptainer/internal/pkg/buildcfg"
	"github.com/apptainer/apptainer/internal/pkg/instance"
	apptainerImage "github.com/apptainer/apptainer/pkg/image"
	apptainerConfig "github.com/apptainer/apptainer/pkg/runtime/engine/apptainer/config"
	"github.com/apptainer/apptainer/pkg/runtime/engine/sandbox"
	sandboxConfig "github.com/apptainer/apptainer/pkg/runtime/engine/sandbox/config"
	"github.com/apptainer/apptainer/pkg/sylog"
)

// execSandbox is the microVM (sandbox engine) launch path. It is distinct
// from the default user namespace path; it configures and hands off to the
// sandbox engine in-process.
//
// The engine boots the base image, binds the SIF read-only, composes the
// guest root from the SIF's squashfs partition plus the writable ext4 upper,
// and runs the requested action as the caller.
//
// The caller identity mirrors apptainer's model: the host's current user is
// resolved from the host's /etc/passwd (never out of the image, never root
// by default). The host home directory is shared with the guest (apptainer's
// model, not the docker model) unless --contain / --nohome are set.
func (l *Launcher) execSandbox(ctx context.Context, image string, args []string, instanceName string) (int, error) {
	cfg := sandboxConfig.NewConfig()
	cfg.Image = image
	cfg.Command = args
	cfg.CPUs = l.sandboxCPUs()
	cfg.MemMiB = l.sandboxMemMiB()
	cfg.UpperMiB = l.sandboxUpperMiB()
	cfg.BaseImage = sandboxConfig.DefaultBaseImage
	cfg.NetworkPublic = true // only needed to (transiently) apk-add tooling in the base image
	cfg.HelperPath = filepath.Join(buildcfg.LIBEXECDIR, "apptainer", "bin", "sandbox-helper")
	cfg.NoHome = l.cfg.NoHome
	cfg.Contain = l.cfg.Contain || l.cfg.ContainAll
	cfg.Quiet = l.cfg.SandboxQuiet
	cfg.Labels = parseSandboxLabels(l.cfg.SandboxLabels)

	// --runscript-timeout bounds the in-guest action (guest-side kill) and
	// the sandbox's total runtime (host-side drain).
	if l.cfg.RunscriptTimeout != "" {
		d, err := parseRunscriptTimeout(l.cfg.RunscriptTimeout)
		if err != nil {
			return 1, err
		}
		cfg.RunscriptTimeout = d
	}

	// Instance mode: launch detached under a deterministic, re-attachable
	// sandbox name derived from the instance name. The engine keeps the
	// sandbox alive after this process exits; `apptainer instance stop`
	// tears it down.
	cfg.Instance = instanceName != ""
	if instanceName != "" {
		if err := instance.CheckName(instanceName); err != nil {
			return 1, err
		}
		cfg.InstanceName = instanceName
	}

	// Wire -B/--bind into the engine as explicit binds. The caller's home is
	// handled separately by the engine (apptainer's model); these are the
	// user-supplied additional binds. Each source is classified by kind so the
	// engine picks the mount strategy (plain dir bind, FUSE image, or FUSE
	// archive).
	if binds, err := apptainerConfig.ParseBindPath(l.cfg.BindPaths); err != nil {
		return 1, fmt.Errorf("while parsing bind paths: %w", err)
	} else {
		for _, b := range binds {
			binding, err := classifyBindSource(b)
			if err != nil {
				return 1, fmt.Errorf("while classifying bind source %q: %w", b.Source, err)
			}
			cfg.Bindings = append(cfg.Bindings, binding)
		}
	}

	// Resolve the caller identity (the host's current user) and set it in
	// the engine config; never default to root, never pick out of the image.
	call, err := sandbox.CallerFromHost()
	if err != nil {
		return 1, fmt.Errorf("while resolving the calling user: %w", err)
	}
	cfg.Caller = call

	// GPU / CDI / network are not supported in the sandbox (microVM) engine.
	// Rather than silently dropping them, fail with a clear error.
	if l.cfg.Nvidia || l.cfg.NvCCLI {
		return 1, errSandboxUnsupported("--nv, --nvccli (GPU/NVIDIA) are not supported in sandbox mode yet")
	}
	if l.cfg.Rocm {
		return 1, errSandboxUnsupported("--rocm is not supported in sandbox mode yet")
	}
	if len(l.cfg.Devices) > 0 {
		return 1, errSandboxUnsupported("device passing (--device) is not supported in sandbox mode yet")
	}
	if len(l.cfg.CdiDirs) > 0 {
		return 1, errSandboxUnsupported("CDI (--cdi-dirs) is not supported in sandbox mode yet")
	}
	if l.cfg.Network != "" || l.cfg.IntelHpu {
		return 1, errSandboxUnsupported("--net/--intelhpu are not supported in sandbox mode yet")
	}

	sylog.Debugf("sandbox engine dispatch: image=%s cpus=%d mem=%dMiB upper=%dMiB instance=%v base=%s caller=%d:%d(%s)",
		image, cfg.CPUs, cfg.MemMiB, cfg.UpperMiB, cfg.Instance, cfg.BaseImage,
		cfg.Caller.UID, cfg.Caller.GID, cfg.Caller.Name)

	code, execErr := sandbox.Exec(ctx, cfg)
	if execErr != nil {
		return code, fmt.Errorf("while executing in sandbox: %w", execErr)
	}
	if code != 0 {
		os.Exit(code) // propagate the guest exit code
	}
	return 0, nil
}

// errSandboxUnsupported wraps a feature that the sandbox engine does not
// yet provide. It is a hard error so users get a clear message rather than
// a silent no-op.
func errSandboxUnsupported(feature string) error {
	return fmt.Errorf("%s", feature)
}

// parseRunscriptTimeout parses a --runscript-timeout into a positive
// duration, returning a clear error for an invalid or non-positive value.
func parseRunscriptTimeout(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid --runscript-timeout %q: %w", s, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--runscript-timeout must be a positive duration, got %q", s)
	}
	return d, nil
}

// parseSandboxLabels turns a set of --sandbox-label KEY=VAL strings into a
// map. Entries without a "=" are ignored with a debug log so a malformed flag
// does not abort the launch.
func parseSandboxLabels(labels []string) map[string]string {
	out := make(map[string]string, len(labels))
	for _, kv := range labels {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			sylog.Debugf("ignoring malformed --sandbox-label %q (want KEY=VAL)", kv)
			continue
		}
		out[kv[:eq]] = kv[eq+1:]
	}
	return out
}

// classifyBindSource inspects a parsed bind spec and returns a sandbox binding
// with the correct kind, sub-path, offset, and filesystem. Directories map to
// a plain virtiofs dir bind; explicit image-src / archive-src options select
// the matching FUSE mount; an unqualified file is sniffed.
func classifyBindSource(b apptainerConfig.BindPath) (sandboxConfig.Binding, error) {
	dst := b.Destination
	ro := b.Readonly()
	src := b.Source

	// An explicit source option takes precedence: it names the in-source path.
	if imageSrc := b.ImageSrc(); imageSrc != "" {
		return buildImageBinding(src, dst, imageSrc, b.ID(), ro)
	}
	if archiveSrc := b.ArchiveSrc(); archiveSrc != "" {
		return buildArchiveBinding(src, dst, archiveSrc), nil
	}

	fi, err := os.Stat(src)
	if err != nil {
		// Not stat'able: leave Kind empty (a plain dir bind) so the engine
		// surfaces a clear error at mount time rather than here.
		return sandboxConfig.Binding{Src: src, Dst: dst, Readonly: ro}, nil
	}
	if fi.IsDir() {
		return sandboxConfig.Binding{Src: src, Dst: dst, Readonly: ro, Kind: sandboxConfig.BindingKindDir}, nil
	}
	// A file without an explicit image-src / archive-src: sniff and classify
	// so the user still gets the mounted-in-source (mirrors apptainer, which
	// also binds the whole source).
	img, err := apptainerImage.Init(src, false, false)
	if err != nil {
		return sandboxConfig.Binding{Src: src, Dst: dst, Readonly: ro, Kind: sandboxConfig.BindingKindDir}, nil
	}
	defer img.File.Close()
	switch img.Type {
	case apptainerImage.SQUASHFS, apptainerImage.EXT3, apptainerImage.SIF:
		return buildImageBinding(src, dst, "/", "", ro)
	case apptainerImage.TAR:
		return buildArchiveBinding(src, dst, "/"), nil
	default:
		return sandboxConfig.Binding{Src: src, Dst: dst, Readonly: ro, Kind: sandboxConfig.BindingKindDir}, nil
	}
}

// buildImageBinding reads an image source (SIF, standalone squashfs, or ext3)
// and returns an image-src binding carrying the first data partition's offset,
// filesystem, and the requested in-image sub-path. When id is non-empty and
// the image is a SIF (or any multi-partition image with descriptor IDs), the
// partition whose ID matches is selected (mirrors apptainer's `id=` option).
func buildImageBinding(src, dst, subPath, id string, ro bool) (sandboxConfig.Binding, error) {
	img, err := apptainerImage.Init(src, false, false)
	if err != nil {
		return sandboxConfig.Binding{}, fmt.Errorf("while reading image %s: %w", src, err)
	}
	defer img.File.Close()

	parts, err := img.GetDataPartitions()
	if err != nil || len(parts) == 0 {
		return sandboxConfig.Binding{}, fmt.Errorf("no data partition in %s (image-src requires a partitioned image)", src)
	}
	part := selectDataPartition(parts, id)
	var fstype string
	switch part.Type {
	case apptainerImage.SQUASHFS:
		fstype = "squashfs"
	case apptainerImage.EXT3:
		fstype = "ext3"
	default:
		return sandboxConfig.Binding{}, fmt.Errorf("unsupported image partition type %d in %s", part.Type, src)
	}

	return sandboxConfig.Binding{
		Src:      src,
		Dst:      dst,
		Readonly: ro,
		Kind:     sandboxConfig.BindingKindImage,
		SubPath:  ensureLeadingSlash(subPath),
		Offset:   part.Offset,
		Fstype:   fstype,
	}, nil
}

// selectDataPartition returns the data partition to mount: the one whose
// descriptor ID matches id (when id is set and present), else the first.
func selectDataPartition(parts []apptainerImage.Section, id string) apptainerImage.Section {
	if id == "" {
		return parts[0]
	}
	idd, err := strconv.ParseUint(id, 10, 32)
	if err != nil {
		return parts[0]
	}
	for _, p := range parts {
		if p.ID == uint32(idd) {
			return p
		}
	}
	return parts[0]
}

// buildArchiveBinding returns an archive-src binding for a tar (compressed or
// not) source. Archive mounts are always read-only, matching apptainer.
func buildArchiveBinding(src, dst, subPath string) sandboxConfig.Binding {
	return sandboxConfig.Binding{
		Src:      src,
		Dst:      dst,
		Readonly: true,
		Kind:     sandboxConfig.BindingKindArchive,
		SubPath:  ensureLeadingSlash(subPath),
		Fstype:   "archive",
	}
}

// ensureLeadingSlash returns path with a leading "/" prepended when absent.
func ensureLeadingSlash(p string) string {
	if p == "" {
		return "/"
	}
	if len(p) > 0 && p[0] == '/' {
		return p
	}
	return "/" + p
}

// sandboxCPUs returns the configured sandbox vCPU count, using the engine
// default when none was supplied on the command line.
func (l *Launcher) sandboxCPUs() int {
	if l.cfg.SandboxCPUs > 0 {
		return l.cfg.SandboxCPUs
	}
	return sandboxConfig.DefaultCPUs
}

// sandboxMemMiB returns the configured sandbox memory reservation.
func (l *Launcher) sandboxMemMiB() int {
	if l.cfg.SandboxMemMiB > 0 {
		return l.cfg.SandboxMemMiB
	}
	return sandboxConfig.DefaultMemMiB
}

// sandboxUpperMiB returns the configured sandbox writable root disk size.
func (l *Launcher) sandboxUpperMiB() int {
	if l.cfg.SandboxUpperMiB > 0 {
		return l.cfg.SandboxUpperMiB
	}
	return sandboxConfig.DefaultUpperMiB
}

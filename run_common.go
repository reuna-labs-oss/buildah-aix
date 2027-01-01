//go:build linux || freebsd || aix

package buildah

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-tools/generate"
	"github.com/opencontainers/selinux/go-selinux/label"
	"github.com/sirupsen/logrus"
	"go.podman.io/buildah/copier"
	"go.podman.io/buildah/define"
	"go.podman.io/buildah/internal"
	"go.podman.io/buildah/internal/tmpdir"
	"go.podman.io/buildah/internal/volumes"
	"go.podman.io/buildah/pkg/overlay"
	"go.podman.io/buildah/pkg/sshagent"
	"go.podman.io/buildah/util"
	"go.podman.io/common/libnetwork/etchosts"
	"go.podman.io/common/libnetwork/resolvconf"
	"go.podman.io/common/pkg/config"
	"go.podman.io/common/pkg/subscriptions"
	"go.podman.io/image/v5/types"
	"go.podman.io/storage/pkg/fileutils"
	"go.podman.io/storage/pkg/idtools"
	"go.podman.io/storage/pkg/ioutils"
	"go.podman.io/storage/pkg/lockfile"
	"go.podman.io/storage/pkg/mount"
	"go.podman.io/storage/pkg/unshare"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func (b *Builder) createResolvConf(rdir string, chownOpts *idtools.IDPair) (string, error) {
	cfile := filepath.Join(rdir, "resolv.conf")
	f, err := os.Create(cfile)
	if err != nil {
		return "", err
	}
	defer f.Close()

	uid := 0
	gid := 0
	if chownOpts != nil {
		uid = chownOpts.UID
		gid = chownOpts.GID
	}
	if err = f.Chown(uid, gid); err != nil {
		return "", err
	}

	if err := relabel(cfile, b.MountLabel, false); err != nil {
		return "", err
	}
	return cfile, nil
}

// addResolvConf copies files from host and sets them up to bind mount into container
func (b *Builder) addResolvConfEntries(file string, networkNameServer []string,
	spec *specs.Spec, keepHostServers, ipv6 bool,
) error {
	defaultConfig, err := config.Default()
	if err != nil {
		return fmt.Errorf("failed to get config: %w", err)
	}

	var namespaces []specs.LinuxNamespace
	if spec.Linux != nil {
		namespaces = spec.Linux.Namespaces
	}

	dnsServers, dnsSearch, dnsOptions := b.CommonBuildOpts.DNSServers, b.CommonBuildOpts.DNSSearch, b.CommonBuildOpts.DNSOptions
	nameservers := make([]string, 0, len(defaultConfig.Containers.DNSServers.Get())+len(dnsServers))
	nameservers = append(nameservers, defaultConfig.Containers.DNSServers.Get()...)
	nameservers = append(nameservers, dnsServers...)

	searches := make([]string, 0, len(defaultConfig.Containers.DNSSearches.Get())+len(dnsSearch))
	searches = append(searches, defaultConfig.Containers.DNSSearches.Get()...)
	searches = append(searches, dnsSearch...)

	options := make([]string, 0, len(defaultConfig.Containers.DNSOptions.Get())+len(dnsOptions))
	options = append(options, defaultConfig.Containers.DNSOptions.Get()...)
	options = append(options, dnsOptions...)

	if len(nameservers) == 0 {
		nameservers = networkNameServer
	}

	if err := resolvconf.New(&resolvconf.Params{
		Path:            file,
		Namespaces:      namespaces,
		IPv6Enabled:     ipv6,
		KeepHostServers: keepHostServers,
		Nameservers:     nameservers,
		Searches:        searches,
		Options:         options,
	}); err != nil {
		return fmt.Errorf("building resolv.conf for container %s: %w", b.ContainerID, err)
	}

	return nil
}

// createHostsFile creates a containers hosts file
func (b *Builder) createHostsFile(rdir string, chownOpts *idtools.IDPair) (string, error) {
	targetfile := filepath.Join(rdir, "hosts")
	f, err := os.Create(targetfile)
	if err != nil {
		return "", err
	}
	defer f.Close()
	uid := 0
	gid := 0
	if chownOpts != nil {
		uid = chownOpts.UID
		gid = chownOpts.GID
	}
	if err := f.Chown(uid, gid); err != nil {
		return "", err
	}
	if err := relabel(targetfile, b.MountLabel, false); err != nil {
		return "", err
	}

	return targetfile, nil
}

func (b *Builder) addHostsEntries(file, imageRoot string, entries etchosts.HostEntries, exclude []net.IP, preferIP string) error {
	conf, err := config.Default()
	if err != nil {
		return err
	}

	base, err := etchosts.GetBaseHostFile(conf.Containers.BaseHostsFile, imageRoot)
	if err != nil {
		return err
	}
	return etchosts.New(&etchosts.Params{
		BaseFile:   base,
		ExtraHosts: b.CommonBuildOpts.AddHost,
		HostContainersInternalIP: etchosts.GetHostContainersInternalIP(etchosts.HostContainersInternalOptions{
			Conf:     conf,
			Exclude:  exclude,
			PreferIP: preferIP,
		}),
		TargetFile:   file,
		ContainerIPs: entries,
	})
}

// generateHostname creates a containers /etc/hostname file
func (b *Builder) generateHostname(rdir, hostname string, chownOpts *idtools.IDPair) (string, error) {
	cfile := filepath.Join(rdir, "hostname")
	if err := ioutils.AtomicWriteFile(cfile, append([]byte(hostname), '\n'), 0o644); err != nil {
		return "", fmt.Errorf("writing /etc/hostname into the container: %w", err)
	}

	uid := 0
	gid := 0
	if chownOpts != nil {
		uid = chownOpts.UID
		gid = chownOpts.GID
	}
	if err := os.Chown(cfile, uid, gid); err != nil {
		return "", err
	}
	if err := relabel(cfile, b.MountLabel, false); err != nil {
		return "", err
	}

	return cfile, nil
}

func setupTerminal(g *generate.Generator, terminalPolicy TerminalPolicy, terminalSize *specs.Box) {
	switch terminalPolicy {
	case DefaultTerminal:
		onTerminal := term.IsTerminal(unix.Stdin) && term.IsTerminal(unix.Stdout) && term.IsTerminal(unix.Stderr)
		if onTerminal {
			logrus.Debugf("stdio is a terminal, defaulting to using a terminal")
		} else {
			logrus.Debugf("stdio is not a terminal, defaulting to not using a terminal")
		}
		g.SetProcessTerminal(onTerminal)
	case WithTerminal:
		g.SetProcessTerminal(true)
	case WithoutTerminal:
		g.SetProcessTerminal(false)
	}
	if terminalSize != nil {
		g.SetProcessConsoleSize(terminalSize.Width, terminalSize.Height)
	}
}

// Search for a command that isn't given as an absolute path using the $PATH
// under the rootfs.  We can't resolve absolute symbolic links without
// chroot()ing, which we may not be able to do, so just accept a link as a
// valid resolution.
func runLookupPath(g *generate.Generator, command []string) []string {
	// Look for the configured $PATH.
	spec := g.Config
	envPath := ""
	for i := range spec.Process.Env {
		if strings.HasPrefix(spec.Process.Env[i], "PATH=") {
			envPath = spec.Process.Env[i]
		}
	}
	// If there is no configured $PATH, supply one.
	if envPath == "" {
		defaultPath := "/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin"
		envPath = "PATH=" + defaultPath
		g.AddProcessEnv("PATH", defaultPath)
	}
	// No command, nothing to do.
	if len(command) == 0 {
		return command
	}
	// Command is already an absolute path, use it as-is.
	if filepath.IsAbs(command[0]) {
		return command
	}
	// For each element in the PATH,
	for _, pathEntry := range filepath.SplitList(envPath[5:]) {
		// if it's the empty string, it's ".", which is the Cwd,
		if pathEntry == "" {
			pathEntry = spec.Process.Cwd
		}
		// build the absolute path which it might be,
		candidate := filepath.Join(pathEntry, command[0])
		// check if it's there,
		if fi, err := os.Lstat(filepath.Join(spec.Root.Path, candidate)); fi != nil && err == nil {
			// and if it's not a directory, and either a symlink or executable,
			if !fi.IsDir() && ((fi.Mode()&os.ModeSymlink != 0) || (fi.Mode()&0o111 != 0)) {
				// use that.
				return append([]string{candidate}, command[1:]...)
			}
		}
	}
	return command
}

func (b *Builder) configureUIDGID(g *generate.Generator, mountPoint string, options RunOptions) (string, error) {
	// Set the user UID/GID/supplemental group list/capabilities lists.
	user, homeDir, err := b.userForRun(mountPoint, options.User)
	if err != nil {
		return "", err
	}
	if err := setupCapabilities(g, b.Capabilities, options.AddCapabilities, options.DropCapabilities); err != nil {
		return "", err
	}
	g.SetProcessUID(user.UID)
	g.SetProcessGID(user.GID)
	g.AddProcessAdditionalGid(user.GID)
	for _, gid := range user.AdditionalGids {
		g.AddProcessAdditionalGid(gid)
	}
	for _, group := range b.GroupAdd {
		if group == "keep-groups" {
			if len(b.GroupAdd) > 1 {
				return "", errors.New("the '--group-add keep-groups' option is not allowed with any other --group-add options")
			}
			g.AddAnnotation("run.oci.keep_original_groups", "1")
			continue
		}
		gid, err := strconv.ParseUint(group, 10, 32)
		if err != nil {
			return "", err
		}
		g.AddProcessAdditionalGid(uint32(gid))
	}
	if options.Umask != nil {
		g.SetProcessUmask(*options.Umask)
	}

	// Remove capabilities if not running as root except Bounding set
	if user.UID != 0 && g.Config.Process.Capabilities != nil {
		bounding := g.Config.Process.Capabilities.Bounding
		g.ClearProcessCapabilities()
		g.Config.Process.Capabilities.Bounding = bounding
	}

	return homeDir, nil
}

func (b *Builder) configureEnvironment(g *generate.Generator, options RunOptions, defaultEnv []string) error {
	g.ClearProcessEnv()

	conf, err := config.Default()
	if err != nil {
		return fmt.Errorf("failed to get container config: %w", err)
	}
	for _, envSpec := range conf.Containers.Env.Get() {
		env := strings.SplitN(envSpec, "=", 2)
		// Only pass proxy environment variables configured in containers.conf into build RUN steps.
		// Arbitrary environment variables from containers.conf are excluded to preserve build reproducibility
		// and avoid subtle build-to-build differences across environments.
		if len(env) > 1 && slices.Contains(config.ProxyEnv, env[0]) {
			g.AddProcessEnv(env[0], env[1])
		}
	}

	if b.CommonBuildOpts.HTTPProxy {
		for _, envSpec := range config.ProxyEnv {
			if envVal, ok := os.LookupEnv(envSpec); ok {
				g.AddProcessEnv(envSpec, envVal)
			}
		}
	}

	for _, envSpec := range util.MergeEnv(util.MergeEnv(defaultEnv, b.Env()), options.Env) {
		env := strings.SplitN(envSpec, "=", 2)
		if len(env) > 1 {
			g.AddProcessEnv(env[0], env[1])
		}
	}
	return nil
}

// If this succeeds, after the command which uses the spec finishes running,
// the caller must call b.cleanupRunMounts() on the returned runMountArtifacts
// structure.
func (b *Builder) setupMounts(ctx context.Context, mountPoint string, spec *specs.Spec, bundlePath string, optionMounts []specs.Mount, bindFiles map[string]string, builtinVolumes []string, compatBuiltinVolumes types.OptionalBool, volumeMounts []string, runFileMounts []string, runMountInfo runMountInfo) (*runMountArtifacts, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Start building a new list of mounts.
	var mounts []specs.Mount
	haveMount := func(destination string) bool {
		for _, mount := range mounts {
			if mount.Destination == destination {
				// Already have something to mount there.
				return true
			}
		}
		return false
	}

	specMounts, err := setupSpecialMountSpecChanges(spec, b.CommonBuildOpts.ShmSize)
	if err != nil {
		return nil, err
	}

	// Get the list of files we need to bind into the container.
	bindFileMounts := runSetupBoundFiles(bundlePath, bindFiles)

	// After this point we need to know the per-container persistent storage directory.
	cdir, err := b.store.ContainerDirectory(b.ContainerID)
	if err != nil {
		return nil, fmt.Errorf("determining work directory for container %q: %w", b.ContainerID, err)
	}

	// Figure out which UID and GID to tell the subscriptions package to use
	// for files that it creates.
	rootUID, rootGID, err := util.GetHostRootIDs(spec)
	if err != nil {
		return nil, err
	}

	// Get host UID and GID of the container process.
	uidMap := []specs.LinuxIDMapping{}
	gidMap := []specs.LinuxIDMapping{}
	if spec.Linux != nil {
		uidMap = spec.Linux.UIDMappings
		gidMap = spec.Linux.GIDMappings
	}
	processUID, processGID, err := util.GetHostIDs(uidMap, gidMap, spec.Process.User.UID, spec.Process.User.GID)
	if err != nil {
		return nil, err
	}

	// Get the list of subscriptions mounts.
	subscriptionMounts := subscriptions.MountsWithUIDGID(b.MountLabel, cdir, b.DefaultMountsFilePath, mountPoint, int(rootUID), int(rootGID), unshare.IsRootless(), false)

	idMaps := IDMaps{
		uidmap:     uidMap,
		gidmap:     gidMap,
		rootUID:    int(rootUID),
		rootGID:    int(rootGID),
		processUID: int(processUID),
		processGID: int(processGID),
	}
	// Get the list of mounts that are just for this Run() call.
	runMounts, mountArtifacts, err := b.runSetupRunMounts(ctx, bundlePath, runFileMounts, runMountInfo, idMaps)
	if err != nil {
		return nil, err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			if err := b.cleanupRunMounts(mountArtifacts); err != nil {
				b.Logger.Debugf("cleaning up run mounts: %v", err)
			}
		}
	}()
	// Add temporary copies of the contents of volume locations at the
	// volume locations, unless we already have something there.
	builtins, err := runSetupBuiltinVolumes(ctx, b.MountLabel, mountPoint, cdir, builtinVolumes, compatBuiltinVolumes, int(rootUID), int(rootGID))
	if err != nil {
		return nil, err
	}

	// Get the list of explicitly-specified volume mounts.
	mountLabel := ""
	if spec.Linux != nil {
		mountLabel = spec.Linux.MountLabel
	}
	volumes, overlayDirs, err := b.runSetupVolumeMounts(mountLabel, volumeMounts, optionMounts, idMaps)
	if err != nil {
		return nil, err
	}
	mountArtifacts.RunOverlayDirs = append(mountArtifacts.RunOverlayDirs, overlayDirs...)

	allMounts := util.SortMounts(slices.Concat(volumes, builtins, runMounts, subscriptionMounts, bindFileMounts, specMounts))

	// Add them all, in the preferred order, except where they conflict with something that was previously added.
	for _, mount := range allMounts {
		if haveMount(mount.Destination) {
			// Already mounting something there, no need to bother with this one.
			continue
		}
		// Add the mount.
		mounts = append(mounts, mount)
	}

	// Some mounts require env vars to be set, do these here
	spec.Process.Env = append(spec.Process.Env, mountArtifacts.EnvVars...)

	// Set the list in the spec.
	spec.Mounts = mounts
	succeeded = true
	return mountArtifacts, nil
}

func runSetupBuiltinVolumes(ctx context.Context, mountLabel, mountPoint, containerDir string, builtinVolumes []string, compatBuiltinVolumes types.OptionalBool, rootUID, rootGID int) ([]specs.Mount, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	var mounts []specs.Mount
	hostOwner := idtools.IDPair{UID: rootUID, GID: rootGID}
	// Add temporary copies of the contents of volume locations at the
	// volume locations, unless we already have something there.
	for _, volume := range builtinVolumes {
		// Make sure the volume exists in the rootfs.
		createDirPerms := os.FileMode(0o755)
		err := copier.MkdirContext(ctx, mountPoint, filepath.Join(mountPoint, volume), copier.MkdirOptions{
			ChownNew: &hostOwner,
			ChmodNew: &createDirPerms,
		})
		if err != nil {
			return nil, fmt.Errorf("ensuring volume path %q: %w", filepath.Join(mountPoint, volume), err)
		}
		// If we're not being asked to bind mount anonymous volumes
		// onto the volume paths, we're done here.
		if compatBuiltinVolumes != types.OptionalBoolTrue {
			continue
		}
		// If we need to, create the directory that we'll use to hold
		// the volume contents.  If we do need to create it, then we'll
		// need to populate it, too, so make a note of that.
		volumePath := filepath.Join(containerDir, "buildah-volumes", digest.Canonical.FromString(volume).Hex())
		initializeVolume := false
		if err := fileutils.Exists(volumePath); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			logrus.Debugf("setting up built-in volume path at %q for %q", volumePath, volume)
			if err = os.MkdirAll(volumePath, 0o755); err != nil {
				return nil, err
			}
			if err = relabel(volumePath, mountLabel, false); err != nil {
				return nil, err
			}
			initializeVolume = true
		}
		// Read the attributes of the volume's location in the rootfs.
		srcPath, err := copier.EvalContext(ctx, mountPoint, filepath.Join(mountPoint, volume), copier.EvalOptions{})
		if err != nil {
			return nil, fmt.Errorf("evaluating path %q: %w", srcPath, err)
		}
		stat, err := os.Stat(srcPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		// If we need to populate the mounted volume's contents with
		// content from the rootfs, set it up now.
		if initializeVolume {
			if err = os.Chmod(volumePath, stat.Mode().Perm()); err != nil {
				return nil, err
			}
			if err = os.Chown(volumePath, int(stat.Sys().(*syscall.Stat_t).Uid), int(stat.Sys().(*syscall.Stat_t).Gid)); err != nil {
				return nil, err
			}
			logrus.Debugf("populating directory %q for volume %q using contents of %q", volumePath, volume, srcPath)
			if err = extractWithTar(ctx, mountPoint, srcPath, volumePath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("populating directory %q for volume %q using contents of %q: %w", volumePath, volume, srcPath, err)
			}
		}
		// Add the bind mount.
		mounts = append(mounts, specs.Mount{
			Source:      volumePath,
			Destination: volume,
			Type:        define.TypeBind,
			Options:     define.BindOptions,
		})
	}
	return mounts, nil
}

// runSetupRunMounts sets up mounts that exist only in this RUN, not in subsequent runs
//
// If this function succeeds, the caller must free the returned
// runMountArtifacts by calling b.cleanupRunMounts() after the command being
// executed with those mounts has finished.
func (b *Builder) runSetupRunMounts(ctx context.Context, bundlePath string, mounts []string, sources runMountInfo, idMaps IDMaps) ([]specs.Mount, *runMountArtifacts, error) {
	tmpFiles := make([]string, 0, len(mounts))
	mountImages := make([]string, 0, len(mounts))
	intermediateMounts := make([]string, 0, len(mounts))
	finalMounts := make([]specs.Mount, 0, len(mounts))
	agents := make([]*sshagent.AgentServer, 0, len(mounts))
	var envVars []string
	targetLocks := []*lockfile.LockFile{}
	var overlayDirs []string
	succeeded := false
	defer func() {
		if !succeeded {
			for _, agent := range agents {
				servePath := agent.ServePath()
				if err := agent.Shutdown(); err != nil {
					b.Logger.Errorf("shutting down SSH agent at %q: %v", servePath, err)
				}
			}
			for _, overlayDir := range overlayDirs {
				if err := overlay.RemoveTemp(overlayDir); err != nil {
					b.Logger.Error(err.Error())
				}
			}
			for _, intermediateMount := range intermediateMounts {
				if err := mount.Unmount(intermediateMount); err != nil {
					b.Logger.Errorf("unmounting %q: %v", intermediateMount, err)
				}
				if err := os.Remove(intermediateMount); err != nil {
					b.Logger.Errorf("removing should-be-empty directory %q: %v", intermediateMount, err)
				}
			}
			for _, mountImage := range mountImages {
				if _, err := b.store.UnmountImage(mountImage, false); err != nil {
					b.Logger.Error(err.Error())
				}
			}
			for _, tmpFile := range tmpFiles {
				if err := os.Remove(tmpFile); err != nil && !errors.Is(err, os.ErrNotExist) {
					b.Logger.Error(err.Error())
				}
			}
			volumes.UnlockLockArray(targetLocks)
		}
	}()
	for _, mount := range mounts {
		var bundleMountsDir string

		tokens := strings.Split(mount, ",")

		// If `type` is not set default to TypeBind
		mountType := define.TypeBind

		for _, field := range tokens {
			if strings.HasPrefix(field, "type=") {
				kv := strings.Split(field, "=")
				if len(kv) != 2 {
					return nil, nil, errors.New("invalid mount type")
				}
				mountType = kv[1]
			}
		}
		switch mountType {
		case "secret":
			mountOrEnvSpec, err := b.getSecretMount(tokens, sources.Secrets, idMaps, sources.WorkDir)
			if err != nil {
				return nil, nil, err
			}
			if mountOrEnvSpec.Mount != nil {
				finalMounts = append(finalMounts, *mountOrEnvSpec.Mount)
			}
			if mountOrEnvSpec.EnvFile != "" {
				tmpFiles = append(tmpFiles, mountOrEnvSpec.EnvFile)
			}
			if mountOrEnvSpec.EnvVariable != "" {
				envVars = append(envVars, mountOrEnvSpec.EnvVariable)
			}
		case "ssh":
			mountSpec, agent, err := b.getSSHMount(tokens, len(agents), sources.SSHSources, idMaps)
			if err != nil {
				return nil, nil, err
			}
			if mountSpec != nil {
				finalMounts = append(finalMounts, *mountSpec)
				if len(agents) == 0 {
					envVars = append(envVars, "SSH_AUTH_SOCK="+mountSpec.Destination)
				}
				agents = append(agents, agent)
			}
		case define.TypeBind:
			if bundleMountsDir == "" {
				var err error
				if bundleMountsDir, err = os.MkdirTemp(bundlePath, "mounts"); err != nil {
					return nil, nil, err
				}
			}
			mountSpec, image, intermediateMount, overlayDir, err := b.getBindMount(ctx, sources.SystemContext, tokens, sources.ContextDir, sources.StageMountPoints, idMaps, sources.WorkDir, bundleMountsDir)
			if err != nil {
				return nil, nil, err
			}
			if image != "" {
				mountImages = append(mountImages, image)
			}
			if intermediateMount != "" {
				intermediateMounts = append(intermediateMounts, intermediateMount)
			}
			if overlayDir != "" {
				overlayDirs = append(overlayDirs, overlayDir)
			}
			finalMounts = append(finalMounts, *mountSpec)
		case "tmpfs":
			mountSpec, err := b.getTmpfsMount(tokens, idMaps, sources.WorkDir)
			if err != nil {
				return nil, nil, err
			}
			finalMounts = append(finalMounts, *mountSpec)
		case "cache":
			if bundleMountsDir == "" {
				var err error
				if bundleMountsDir, err = os.MkdirTemp(bundlePath, "mounts"); err != nil {
					return nil, nil, err
				}
			}
			mountSpec, image, intermediateMount, overlayDir, tl, err := b.getCacheMount(ctx, sources.SystemContext, tokens, sources.StageMountPoints, idMaps, sources.WorkDir, bundleMountsDir)
			if err != nil {
				return nil, nil, err
			}
			if image != "" {
				mountImages = append(mountImages, image)
			}
			if intermediateMount != "" {
				intermediateMounts = append(intermediateMounts, intermediateMount)
			}
			if overlayDir != "" {
				overlayDirs = append(overlayDirs, overlayDir)
			}
			if tl != nil {
				targetLocks = append(targetLocks, tl)
			}
			finalMounts = append(finalMounts, *mountSpec)
		default:
			return nil, nil, fmt.Errorf("invalid mount type %q", mountType)
		}
	}
	succeeded = true
	artifacts := &runMountArtifacts{
		RunOverlayDirs:     overlayDirs,
		Agents:             agents,
		MountedImages:      mountImages,
		TargetLocks:        targetLocks,
		IntermediateMounts: intermediateMounts,
		EnvVars:            envVars,
	}
	return finalMounts, artifacts, nil
}

func (b *Builder) getBindMount(ctx context.Context, sys *types.SystemContext, tokens []string, contextDir string, stageMountPoints map[string]internal.StageMountDetails, idMaps IDMaps, workDir, tmpDir string) (*specs.Mount, string, string, string, error) {
	if contextDir == "" {
		return nil, "", "", "", errors.New("context directory for current run invocation is not configured")
	}
	var optionMounts []specs.Mount
	optionMount, image, intermediateMount, overlayMount, err := volumes.GetBindMount(ctx, sys, tokens, contextDir, b.store, b.MountLabel, stageMountPoints, workDir, tmpDir)
	if err != nil {
		return nil, "", "", "", err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			if overlayMount != "" {
				if err := overlay.RemoveTemp(overlayMount); err != nil {
					b.Logger.Debug(err.Error())
				}
			}
			if intermediateMount != "" {
				if err := mount.Unmount(intermediateMount); err != nil {
					b.Logger.Debugf("unmounting %q: %v", intermediateMount, err)
				}
				if err := os.Remove(intermediateMount); err != nil {
					b.Logger.Debugf("removing should-be-empty directory %q: %v", intermediateMount, err)
				}
			}
			if image != "" {
				if _, err := b.store.UnmountImage(image, false); err != nil {
					b.Logger.Debugf("unmounting image %q: %v", image, err)
				}
			}
		}
	}()
	optionMounts = append(optionMounts, optionMount)
	volumes, overlayDirs, err := b.runSetupVolumeMounts(b.MountLabel, nil, optionMounts, idMaps)
	if err != nil {
		return nil, "", "", "", err
	}
	if len(overlayDirs) != 0 {
		return nil, "", "", "", errors.New("internal error: did not expect a resolved bind mount to use the O flag")
	}
	succeeded = true
	return &volumes[0], image, intermediateMount, overlayMount, nil
}

func (b *Builder) getTmpfsMount(tokens []string, idMaps IDMaps, workDir string) (*specs.Mount, error) {
	var optionMounts []specs.Mount
	mount, err := volumes.GetTmpfsMount(tokens, workDir)
	if err != nil {
		return nil, err
	}
	optionMounts = append(optionMounts, mount)
	volumes, overlayDirs, err := b.runSetupVolumeMounts(b.MountLabel, nil, optionMounts, idMaps)
	if err != nil {
		return nil, err
	}
	if len(overlayDirs) != 0 {
		return nil, errors.New("internal error: did not expect a resolved tmpfs mount to use the O flag")
	}
	return &volumes[0], nil
}

type secretMountOrEnv struct {
	// set if mount created
	Mount *specs.Mount

	// set if caller mount created from temp created env file
	EnvFile string

	// set if caller should add to env variable list
	EnvVariable string
}

func (b *Builder) getSecretMount(tokens []string, secrets map[string]define.Secret, idMaps IDMaps, workdir string) (_ secretMountOrEnv, retErr error) {
	errInvalidSyntax := errors.New("secret should have syntax id=id[,target=path,required=bool,mode=uint,uid=uint,gid=uint,env=dstVarName]")
	if len(tokens) == 0 {
		return secretMountOrEnv{}, errInvalidSyntax
	}
	var id, target, env string
	var required bool
	var uid, gid uint32
	var mode uint32 = 0o400
	var rv secretMountOrEnv
	for _, val := range tokens {
		key, value, hasValue := strings.Cut(val, "=")
		if !hasValue && key != "required" {
			return secretMountOrEnv{}, errInvalidSyntax
		}
		switch key {
		case "type":
			// This is already processed
			continue
		case "id":
			id = value
		case "target", "dst", "destination":
			target = value
			if !filepath.IsAbs(target) {
				target = filepath.Join(workdir, target)
			}
		case "required":
			required = true
			if hasValue {
				var err error
				required, err = strconv.ParseBool(value)
				if err != nil {
					return secretMountOrEnv{}, errInvalidSyntax
				}
			}
		case "mode":
			mode64, err := strconv.ParseUint(value, 8, 32)
			if err != nil {
				return secretMountOrEnv{}, errInvalidSyntax
			}
			mode = uint32(mode64)
		case "uid":
			uid64, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				return secretMountOrEnv{}, errInvalidSyntax
			}
			uid = uint32(uid64)
		case "gid":
			gid64, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				return secretMountOrEnv{}, errInvalidSyntax
			}
			gid = uint32(gid64)
		case "env":
			if value == "" {
				return secretMountOrEnv{}, errInvalidSyntax
			}
			env = value
		default:
			return secretMountOrEnv{}, errInvalidSyntax
		}
	}

	// apply defaults, matching documented behaviour
	if target == "" {
		if env == "" {
			target = "/run/secrets/" + id
		}
	} else {
		if id == "" {
			id = filepath.Base(target)
		}
	}

	if id == "" {
		return secretMountOrEnv{}, errInvalidSyntax
	}

	// first fetch the secret data
	secr, ok := secrets[id]
	if !ok {
		if required {
			return secretMountOrEnv{}, fmt.Errorf("secret required but no secret with id %q found", id)
		}
		return rv, nil
	}
	data, err := secr.ResolveValue()
	if err != nil {
		return secretMountOrEnv{}, err
	}

	// if env is set, then we set that
	if env != "" {
		rv.EnvVariable = env + "=" + string(data)
	}

	// if no target needs to be mounted, then return now, we're done
	if target == "" {
		return rv, nil
	}

	var ctrFileOnHost string

	switch secr.SourceType {
	case "env":
		tmpFile, err := os.CreateTemp(tmpdir.GetTempDir(), "buildah*")
		if err != nil {
			return secretMountOrEnv{}, err
		}
		tmpFile.Close()
		defer func() {
			if retErr != nil {
				os.Remove(tmpFile.Name())
			}
		}()
		rv.EnvFile = tmpFile.Name()
		ctrFileOnHost = tmpFile.Name()
	case "file":
		containerWorkingDir, err := b.store.ContainerDirectory(b.ContainerID)
		if err != nil {
			return secretMountOrEnv{}, err
		}
		ctrFileOnHost = filepath.Join(containerWorkingDir, "secrets", digest.FromString(id).Encoded()[:16])
	default:
		return secretMountOrEnv{}, errors.New("invalid source secret type")
	}

	// Copy secrets to container working dir (or tmp dir if it's an env), since we need to chmod,
	// chown and relabel it for the container user and we don't want to mess with the original file
	if err := os.MkdirAll(filepath.Dir(ctrFileOnHost), 0o755); err != nil {
		return secretMountOrEnv{}, err
	}
	if err := os.WriteFile(ctrFileOnHost, data, 0o644); err != nil {
		return secretMountOrEnv{}, err
	}

	if err := relabel(ctrFileOnHost, b.MountLabel, false); err != nil {
		return secretMountOrEnv{}, err
	}
	hostUID, hostGID, err := util.GetHostIDs(idMaps.uidmap, idMaps.gidmap, uid, gid)
	if err != nil {
		return secretMountOrEnv{}, err
	}
	if err := os.Lchown(ctrFileOnHost, int(hostUID), int(hostGID)); err != nil {
		return secretMountOrEnv{}, err
	}
	if err := os.Chmod(ctrFileOnHost, os.FileMode(mode)); err != nil {
		return secretMountOrEnv{}, err
	}
	rv.Mount = &specs.Mount{
		Destination: target,
		Type:        define.TypeBind,
		Source:      ctrFileOnHost,
		Options:     append(define.BindOptions, "rprivate", "ro"),
	}
	return rv, nil
}

// getSSHMount parses the --mount type=ssh flag in the Containerfile, checks if there's an ssh source provided, and creates and starts an ssh-agent to be forwarded into the container
func (b *Builder) getSSHMount(tokens []string, count int, sshsources map[string]*sshagent.Source, idMaps IDMaps) (*specs.Mount, *sshagent.AgentServer, error) {
	errInvalidSyntax := errors.New("ssh should have syntax id=id[,target=path,required=bool,mode=uint,uid=uint,gid=uint")

	var err error
	var id, target string
	var required bool
	var uid, gid uint32
	var mode uint32 = 0o600
	for _, val := range tokens {
		kv := strings.SplitN(val, "=", 2)
		if len(kv) < 2 {
			return nil, nil, errInvalidSyntax
		}
		switch kv[0] {
		case "type":
			// This is already processed
			continue
		case "id":
			id = kv[1]
		case "target", "dst", "destination":
			target = kv[1]
		case "required":
			required, err = strconv.ParseBool(kv[1])
			if err != nil {
				return nil, nil, errInvalidSyntax
			}
		case "mode":
			mode64, err := strconv.ParseUint(kv[1], 8, 32)
			if err != nil {
				return nil, nil, errInvalidSyntax
			}
			mode = uint32(mode64)
		case "uid":
			uid64, err := strconv.ParseUint(kv[1], 10, 32)
			if err != nil {
				return nil, nil, errInvalidSyntax
			}
			uid = uint32(uid64)
		case "gid":
			gid64, err := strconv.ParseUint(kv[1], 10, 32)
			if err != nil {
				return nil, nil, errInvalidSyntax
			}
			gid = uint32(gid64)
		default:
			return nil, nil, errInvalidSyntax
		}
	}

	if id == "" {
		id = "default"
	}
	// Default location for secrets is /run/buildkit/ssh_agent.{i}
	if target == "" {
		target = fmt.Sprintf("/run/buildkit/ssh_agent.%d", count)
	}

	sshsource, ok := sshsources[id]
	if !ok {
		if required {
			return nil, nil, fmt.Errorf("ssh required but no ssh with id %s found", id)
		}
		return nil, nil, nil
	}
	// Create new agent from keys or socket
	fwdAgent, err := sshagent.NewAgentServer(sshsource)
	if err != nil {
		return nil, nil, err
	}
	// Start ssh server, and get the host sock we're mounting in the container
	hostSock, err := fwdAgent.Serve(b.ProcessLabel)
	if err != nil {
		return nil, nil, err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			if err := fwdAgent.Shutdown(); err != nil {
				b.Logger.Errorf("error shutting down agent: %v", err)
			}
		}
	}()

	if err := relabel(filepath.Dir(hostSock), b.MountLabel, false); err != nil {
		return nil, nil, err
	}
	if err := relabel(hostSock, b.MountLabel, false); err != nil {
		return nil, nil, err
	}
	hostUID, hostGID, err := util.GetHostIDs(idMaps.uidmap, idMaps.gidmap, uid, gid)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Lchown(hostSock, int(hostUID), int(hostGID)); err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(hostSock, os.FileMode(mode)); err != nil {
		return nil, nil, err
	}

	succeeded = true
	newMount := specs.Mount{
		Destination: target,
		Type:        define.TypeBind,
		Source:      hostSock,
		Options:     append(define.BindOptions, "rprivate", "ro"),
	}
	return &newMount, fwdAgent, nil
}

// cleanupRunMounts cleans up run mounts so they only appear in this run.
func (b *Builder) cleanupRunMounts(artifacts *runMountArtifacts) error {
	for _, agent := range artifacts.Agents {
		servePath := agent.ServePath()
		if err := agent.Shutdown(); err != nil {
			return fmt.Errorf("shutting down SSH agent at %q: %v", servePath, err)
		}
	}
	// clean up any overlays we mounted
	for _, overlayDirectory := range artifacts.RunOverlayDirs {
		if err := overlay.RemoveTemp(overlayDirectory); err != nil {
			return err
		}
	}
	// unmount anything that needs unmounting
	for _, intermediateMount := range artifacts.IntermediateMounts {
		if err := mount.Unmount(intermediateMount); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("unmounting %q: %w", intermediateMount, err)
		}
		if err := os.Remove(intermediateMount); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing should-be-empty directory %q: %w", intermediateMount, err)
		}
	}
	// unmount any images we mounted for this run
	for _, image := range artifacts.MountedImages {
		if _, err := b.store.UnmountImage(image, false); err != nil {
			logrus.Debugf("umounting image %q: %v", image, err)
		}
	}
	// unlock locks we took, most likely for cache mounts
	volumes.UnlockLockArray(artifacts.TargetLocks)
	return nil
}

func relabel(path, mountLabel string, shared bool) error {
	if err := label.Relabel(path, mountLabel, shared); err != nil {
		if !errors.Is(err, syscall.ENOTSUP) {
			return err
		}
		logrus.Debugf("Labeling not supported on %q", path)
	}
	return nil
}

// createMountTargets creates empty files or directories that are used as
// targets for mounts in the spec, and makes a note of what it created.
func (b *Builder) createMountTargets(ctx context.Context, spec *specs.Spec) ([]copier.ConditionalRemovePath, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Avoid anything weird happening, just in case.
	if spec == nil || spec.Root == nil {
		return nil, nil
	}
	rootfsPath := spec.Root.Path
	then := time.Unix(0, 0)
	exemptFromTimesPreservation := map[string]struct{}{
		"dev":  {},
		"proc": {},
		"sys":  {},
	}
	exemptFromRemoval := map[string]struct{}{
		"dev":  {},
		"proc": {},
		"sys":  {},
	}
	overridePermissions := map[string]os.FileMode{
		"dev":  0o755,
		"proc": 0o755,
		"sys":  0o755,
	}
	uidmap, gidmap := convertRuntimeIDMaps(b.IDMappingOptions.UIDMap, b.IDMappingOptions.GIDMap)
	targets := copier.EnsureOptions{
		UIDMap: uidmap,
		GIDMap: gidmap,
	}
	for _, mnt := range spec.Mounts {
		typeFlag := byte(tar.TypeDir)
		// If the mount is a "bind" or "rbind" mount, then it's a bind
		// mount, which means the target _could_ be a non-directory.
		// Check the source and make a note.
		if mnt.Type == define.TypeBind || slices.Contains(mnt.Options, "bind") || slices.Contains(mnt.Options, "rbind") {
			if st, err := os.Stat(mnt.Source); err == nil {
				if !st.IsDir() {
					typeFlag = tar.TypeReg
				}
			}
		}
		// Walk the path components from the root all the way down to
		// the target mountpoint and build a list of pathnames that we
		// need to ensure exist.  If we might need to remove them, give
		// them a conspicuous mtime, so that we can detect if they were
		// unmounted and then modified, in which case we'll want to
		// preserve those changes.
		destination := mnt.Destination
		for destination != "" {
			cleanedDestination := strings.Trim(path.Clean(filepath.ToSlash(destination)), "/")
			modTime := &then
			if _, ok := exemptFromTimesPreservation[cleanedDestination]; ok {
				// don't force a timestamp for this path
				modTime = nil
			}
			var mode *os.FileMode
			if _, ok := exemptFromRemoval[cleanedDestination]; ok {
				// we're not going to filter this out later,
				// so don't make it look weird
				perms := os.FileMode(0o755)
				if typeFlag == tar.TypeReg {
					perms = 0o644
				}
				mode = &perms
				modTime = nil
			}
			if perms, ok := overridePermissions[cleanedDestination]; ok {
				// forced permissions
				mode = &perms
			}
			if mode == nil && destination != cleanedDestination {
				// parent directories default to 0o755, for
				// the sake of commands running as UID != 0
				perms := os.FileMode(0o755)
				mode = &perms
			}
			targets.Paths = append(targets.Paths, copier.EnsurePath{
				Path:     destination,
				Typeflag: typeFlag,
				ModTime:  modTime,
				Chmod:    mode,
			})
			typeFlag = tar.TypeDir
			dir, _ := filepath.Split(destination)
			if destination == dir {
				break
			}
			destination = dir
		}
	}
	if len(targets.Paths) == 0 {
		return nil, nil
	}
	created, noted, err := copier.EnsureContext(ctx, rootfsPath, rootfsPath, targets)
	if err != nil {
		return nil, err
	}
	logrus.Debugf("created mount targets at %v", created)
	logrus.Debugf("parents of mount targets at %+v", noted)
	var remove []copier.ConditionalRemovePath
	for _, target := range created {
		cleanedTarget := strings.Trim(path.Clean(filepath.ToSlash(target)), "/")
		if _, ok := exemptFromRemoval[cleanedTarget]; ok {
			continue
		}
		modTime := &then
		if _, ok := exemptFromTimesPreservation[cleanedTarget]; ok {
			modTime = nil
		}
		condition := copier.ConditionalRemovePath{
			Path:    cleanedTarget,
			ModTime: modTime,
			Owner:   &idtools.IDPair{UID: 0, GID: 0},
		}
		remove = append(remove, condition)
	}
	if len(remove) == 0 {
		return nil, nil
	}
	// encode the set of paths we might need to filter out at commit-time
	// in a way that hopefully doesn't break long-running concurrent Run()
	// calls, that lets us also not have to manage any locking for them
	cdir, err := b.store.ContainerDirectory(b.Container)
	if err != nil {
		return nil, fmt.Errorf("finding working container bookkeeping directory: %w", err)
	}
	for excludesDir, exclusions := range map[string][]copier.ConditionalRemovePath{
		containerExcludesDir: remove,
		containerPulledUpDir: noted,
	} {
		if err := os.Mkdir(filepath.Join(cdir, excludesDir), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("creating exclusions directory: %w", err)
		}
		encoded, err := json.Marshal(exclusions)
		if err != nil {
			return nil, fmt.Errorf("encoding list of items to exclude at commit-time: %w", err)
		}
		f, err := os.CreateTemp(filepath.Join(cdir, excludesDir), "filter*"+containerExcludesSubstring)
		if err != nil {
			return nil, fmt.Errorf("creating exclusions file: %w", err)
		}
		defer os.Remove(f.Name())
		defer f.Close()
		if err := ioutils.AtomicWriteFile(strings.TrimSuffix(f.Name(), containerExcludesSubstring), encoded, 0o600); err != nil {
			return nil, fmt.Errorf("writing exclusions file: %w", err)
		}
	}
	// return the set of to-remove-now paths directly, in case the caller would prefer
	// to clear them out itself now instead of waiting until commit-time
	return remove, nil
}

func checkExitCodeError(err error, validExitCodes []int32) error {
	if len(validExitCodes) == 0 {
		return err
	}
	exitCode, ok := exitCodeFromError(err)
	if !ok {
		return err
	}
	if slices.Contains(validExitCodes, exitCode) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("exit status %d is not in the valid exit codes list", exitCode)
}

func exitCodeFromError(err error) (int32, bool) {
	if err == nil {
		return 0, true
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return int32(ee.ExitCode()), true
	}
	return 0, false
}

//go:build aix

package buildah

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/docker/go-units"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/runtime-tools/generate"
	"github.com/sirupsen/logrus"
	"go.podman.io/buildah/bind"
	"go.podman.io/buildah/chroot"
	"go.podman.io/buildah/copier"
	"go.podman.io/buildah/define"
	"go.podman.io/buildah/internal"
	"go.podman.io/buildah/internal/namefs"
	"go.podman.io/buildah/internal/tmpdir"
	"go.podman.io/buildah/internal/volumes"
	"go.podman.io/buildah/pkg/parse"
	butil "go.podman.io/buildah/pkg/util"
	"go.podman.io/common/libnetwork/etchosts"
	"go.podman.io/common/libnetwork/resolvconf"
	nettypes "go.podman.io/common/libnetwork/types"
	"go.podman.io/common/pkg/config"
	"go.podman.io/image/v5/types"
	"go.podman.io/storage"
	"go.podman.io/storage/pkg/fileutils"
	"go.podman.io/storage/pkg/idtools"
	"go.podman.io/storage/pkg/lockfile"
	"go.podman.io/storage/pkg/mount"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// ContainerDevices is an alias for a slice of github.com/opencontainers/runc/libcontainer/configs.Device structures.
type ContainerDevices define.ContainerDevices

// RunContext runs the specified command in the container's root filesystem.
//
// Only chroot isolation is available on AIX.  Anything which the command was
// supposed to be isolated from or limited to, but can't be, is an error.
func (b *Builder) RunContext(ctx context.Context, command []string, options RunOptions) (retErr error) {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	if options.Logger == nil {
		options.Logger = logrus.StandardLogger()
	}

	var runArtifacts *runMountArtifacts
	if len(options.ExternalImageMounts) > 0 {
		defer func() {
			if runArtifacts == nil {
				// we didn't add ExternalImageMounts to the
				// list of images that we're going to unmount
				// yet and make a deferred call that cleans
				// them up, but the caller is expecting us to
				// unmount these for them because we offered to
				for _, image := range options.ExternalImageMounts {
					if _, err := b.store.UnmountImage(image, false); err != nil {
						logrus.Debugf("umounting image %q: %v", image, err)
					}
				}
			}
		}()
	}

	if b.CommonBuildOpts == nil {
		return fmt.Errorf("invalid format on container you must recreate the container")
	}
	if len(command) == 0 {
		return errors.New("no command to run was specified")
	}
	isolation := cmp.Or(options.Isolation, b.Isolation)
	if isolation == IsolationDefault {
		var err error
		if isolation, err = parse.IsolationOption(""); err != nil {
			return err
		}
	}
	if err := b.checkRunOptions(isolation, options); err != nil {
		return err
	}

	p, err := os.MkdirTemp(tmpdir.GetTempDir(), define.Package)
	if err != nil {
		return err
	}
	// Mount points are compared with the mount table, so we need a path
	// without symbolic links.
	path, err := filepath.EvalSymlinks(p)
	if err != nil {
		return err
	}
	logrus.Debugf("using %q to hold bundle data", path)
	defer func() {
		if err := removeBundle(path); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()

	gp := generate.NewFromSpec(&specs.Spec{
		Version: specs.Version,
		Process: &specs.Process{Cwd: string(os.PathSeparator)},
		Root:    &specs.Root{},
	})
	g := &gp

	// Pass a fixed environment to match docker build because passing the whole containers.conf instead would cause
	// subtle and hard-to-debug differences. Proxy variables are the exception, as they are read from containers.conf in configureEnvironment.
	if err := b.configureEnvironment(g, options, []string{"PATH=/usr/bin:/usr/sbin:/etc:/sbin"}); err != nil {
		return err
	}

	if err := addCommonOptsToSpec(b.CommonBuildOpts, g); err != nil {
		return err
	}

	workDir := cmp.Or(options.WorkingDir, b.WorkDir(), string(os.PathSeparator))
	g.SetProcessCwd(workDir)
	mountPoint, err := b.Mount(b.MountLabel)
	if err != nil {
		return fmt.Errorf("mounting container %q: %w", b.ContainerID, err)
	}
	defer func() {
		if err := b.Unmount(); err != nil {
			options.Logger.Errorf("error unmounting container: %v", err)
		}
	}()
	g.SetRootPath(mountPoint)
	g.SetProcessArgs(command)

	// The command uses our standard I/O as it is: a terminal stays one.
	g.SetProcessTerminal(false)

	homeDir, err := b.configureUIDGID(g, mountPoint, options)
	if err != nil {
		return err
	}

	// Now grab the spec from the generator.  Set the generator to nil so that future contributors
	// will quickly be able to tell that they're supposed to be modifying the spec directly from here.
	spec := g.Config
	g = nil

	// The hostname is always the host's.
	if !slices.ContainsFunc(spec.Process.Env, func(env string) bool { return strings.HasPrefix(env, "HOSTNAME=") }) {
		if hostname, err := os.Hostname(); err == nil {
			spec.Process.Env = append(spec.Process.Env, "HOSTNAME="+hostname)
		}
	}

	idPair := &idtools.IDPair{UID: int(spec.Process.User.UID), GID: int(spec.Process.User.GID)}
	mode := os.FileMode(0o755)
	coptions := copier.MkdirOptions{
		ChownNew: idPair,
		ChmodNew: &mode,
	}
	if err := copier.MkdirContext(ctx, mountPoint, filepath.Join(mountPoint, spec.Process.Cwd), coptions); err != nil {
		return err
	}

	bindFiles := make(map[string]string)
	builtinVolumes := b.Volumes()
	rootIDPair := &idtools.IDPair{UID: 0, GID: 0}

	if !options.NoHosts && !slices.Contains(builtinVolumes, config.DefaultHostsFile) {
		hostsFile, err := b.createHostsFile(path, rootIDPair)
		if err != nil {
			return err
		}
		bindFiles[config.DefaultHostsFile] = hostsFile
		if err := b.addHostsEntries(hostsFile, mountPoint, etchosts.HostEntries{}, nil, ""); err != nil {
			return err
		}
	}

	if b.wantResolvConf() && !slices.Contains(builtinVolumes, resolvconf.DefaultResolvConf) {
		resolvFile, err := b.createResolvConf(path, rootIDPair)
		if err != nil {
			return err
		}
		bindFiles[resolvconf.DefaultResolvConf] = resolvFile
		if err := b.addResolvConfEntries(resolvFile, nil, spec, false, true); err != nil {
			return err
		}
	}

	runMountInfo := runMountInfo{
		WorkDir:          workDir,
		ContextDir:       options.ContextDir,
		Secrets:          options.Secrets,
		SSHSources:       options.SSHSources,
		StageMountPoints: options.StageMountPoints,
		SystemContext:    options.SystemContext,
	}

	runArtifacts, err = b.setupMounts(ctx, mountPoint, spec, path, options.Mounts, bindFiles, builtinVolumes, options.CompatBuiltinVolumes, b.CommonBuildOpts.Volumes, options.RunMounts, runMountInfo)
	if err != nil {
		return fmt.Errorf("resolving mountpoints for container %q: %w", b.ContainerID, err)
	}

	// following run was called from `buildah run`
	// and some images were mounted for this run
	// add them to cleanup artifacts
	if len(options.ExternalImageMounts) > 0 {
		runArtifacts.MountedImages = append(runArtifacts.MountedImages, options.ExternalImageMounts...)
	}

	defer func() {
		if err := b.cleanupRunMounts(runArtifacts); err != nil {
			options.Logger.Errorf("unable to cleanup run mounts %v", err)
		}
	}()

	// Check this before creating mount points, which follows symbolic links in
	// the image: /lib is usually one to /usr/lib.
	for _, m := range spec.Mounts {
		for _, destination := range []string{m.Destination, resolveInRoot(mountPoint, m.Destination)} {
			if err := namefs.CheckDestination(destination); err != nil {
				return err
			}
		}
	}

	// Create any mount points that we need that aren't already present in
	// the rootfs, including those for what the chroot package mounts itself.
	targets := *spec
	for _, dir := range append([]string{"/dev", "/proc"}, namefs.HostDirs...) {
		targets.Mounts = append(slices.Clip(targets.Mounts), specs.Mount{Destination: dir, Type: "namefs"})
	}
	createdMountTargets, err := b.createMountTargets(ctx, &targets)
	if err != nil {
		return fmt.Errorf("ensuring mount targets for container %q: %w", b.ContainerID, err)
	}
	defer func() {
		// Attempt to clean up mount targets for the sake of builds
		// that don't commit and rebase at each step, and people using
		// `buildah run` more than once, who don't expect empty mount
		// points to stick around.  They'll still get filtered out at
		// commit-time if another concurrent Run() is keeping something
		// busy.
		if _, err := copier.ConditionalRemoveContext(ctx, mountPoint, mountPoint, copier.ConditionalRemoveOptions{
			UIDMap: b.store.UIDMap(),
			GIDMap: b.store.GIDMap(),
			Paths:  createdMountTargets,
		}); err != nil {
			options.Logger.Errorf("unable to cleanup run mount targets %v", err)
		}
	}()

	err = chroot.RunUsingChrootContext(ctx, spec, path, homeDir, options.Stdin, options.Stdout, options.Stderr, options.NoPivot)
	return checkExitCodeError(err, options.ValidExitCodes)
}

// checkRunOptions returns an error if the command should be isolated or limited
// in a way that is not available on AIX.
func (b *Builder) checkRunOptions(isolation define.Isolation, options RunOptions) error {
	unsupported := func(what string) error {
		return fmt.Errorf("%s is not supported on AIX, where commands run with chroot isolation only", what)
	}

	if isolation != IsolationChroot {
		return unsupported(fmt.Sprintf("isolation type %q", isolation))
	}
	if unix.Geteuid() != 0 {
		return errors.New("running commands on AIX requires root privileges")
	}

	if options.ConfigureNetwork == define.NetworkDisabled || (options.ConfigureNetwork == define.NetworkDefault && b.ConfigureNetwork == define.NetworkDisabled) {
		return unsupported("disabling the network")
	}
	namespaces := slices.Clone(b.NamespaceOptions)
	namespaces.AddOrReplace(options.NamespaceOptions...)
	for _, namespace := range namespaces {
		// There is a chroot, and it is all that the mount namespace is about.
		if namespace.Name != string(specs.MountNamespace) && (!namespace.Host || namespace.Path != "") {
			return unsupported(fmt.Sprintf("a private %s namespace", namespace.Name))
		}
	}
	if len(b.IDMappingOptions.UIDMap) != 0 || len(b.IDMappingOptions.GIDMap) != 0 {
		return unsupported("mapping of user and group IDs")
	}

	defaultConfig, err := config.Default()
	if err != nil {
		return fmt.Errorf("failed to get container config: %w", err)
	}
	defaultCapabilities, err := defaultConfig.Capabilities("", nil, nil)
	if err != nil {
		return err
	}
	if len(options.AddCapabilities) != 0 || len(options.DropCapabilities) != 0 ||
		(len(b.Capabilities) != 0 && !slices.Equal(slices.Sorted(slices.Values(b.Capabilities)), slices.Sorted(slices.Values(defaultCapabilities)))) {
		return unsupported("adding or dropping capabilities")
	}
	if len(options.DeviceSpecs) != 0 || len(b.DeviceSpecs) != 0 {
		return unsupported("adding devices")
	}
	if options.Terminal == WithTerminal && !(term.IsTerminal(unix.Stdin) && term.IsTerminal(unix.Stdout)) {
		return unsupported("allocating a pseudo-terminal")
	}

	common := b.CommonBuildOpts
	switch {
	case common.CPUPeriod != 0, common.CPUQuota != 0, common.CPUShares != 0, common.CPUSetCPUs != "", common.CPUSetMems != "":
		return unsupported("limiting CPU usage")
	case common.Memory != 0, common.MemorySwap != 0:
		return unsupported("limiting memory usage")
	case common.CgroupParent != "":
		return unsupported("setting a cgroup parent")
	case common.NoNewPrivileges:
		return unsupported("the no-new-privileges option")
	case common.SeccompProfilePath != "" && common.SeccompProfilePath != "unconfined":
		return unsupported("a seccomp profile")
	case common.ApparmorProfile != "" && common.ApparmorProfile != "unconfined":
		return unsupported("an AppArmor profile")
	case slices.ContainsFunc(common.LabelOpts, func(opt string) bool { return opt != "disable" }):
		return unsupported("SELinux labeling")
	case len(common.Masks) != 0:
		return unsupported("masking paths")
	case len(common.OCIHooksDir) != 0:
		return unsupported("running OCI hooks")
	}
	return nil
}

// resolveInRoot returns destination, a path in the container, with all symbolic
// links resolved, or "/" if that is not possible.
func resolveInRoot(root, destination string) string {
	target, err := securejoin.SecureJoin(root, destination)
	if err != nil {
		return "/"
	}
	return "/" + strings.TrimPrefix(strings.TrimPrefix(target, filepath.Clean(root)), "/")
}

// removeBundle removes the directory that held a command's mount points, unless
// some are still in use: removing it then would remove the contents of volumes.
func removeBundle(path string) error {
	mounts, err := mount.GetMounts()
	if err != nil {
		return fmt.Errorf("not removing %q, unable to check if anything is mounted there: %w", path, err)
	}
	var busy []string
	for _, m := range mounts {
		if strings.HasPrefix(m.Mountpoint, path+string(os.PathSeparator)) {
			busy = append(busy, m.Mountpoint)
		}
	}
	if len(busy) > 0 {
		return fmt.Errorf("not removing %q, run umount for these mounts, last one first, and then remove it: %q", path, busy)
	}
	return os.RemoveAll(path)
}

// wantResolvConf returns true if the container should be given a resolv.conf.
// Creating one on a host that has none would make the resolver look for a name
// server on the host, and time out, instead of using /etc/hosts only.
func (b *Builder) wantResolvConf() bool {
	opts := b.CommonBuildOpts
	if len(opts.DNSServers) == 1 && strings.ToLower(opts.DNSServers[0]) == "none" {
		return false
	}
	return len(opts.DNSServers)+len(opts.DNSSearch)+len(opts.DNSOptions) > 0 || fileutils.Exists(resolvconf.DefaultResolvConf) == nil
}

func addCommonOptsToSpec(commonOpts *define.CommonBuildOptions, g *generate.Generator) error {
	defaultContainerConfig, err := config.Default()
	if err != nil {
		return fmt.Errorf("failed to get container config: %w", err)
	}
	for _, u := range slices.Concat(defaultContainerConfig.Containers.DefaultUlimits.Get(), commonOpts.Ulimit) {
		var ul *units.Ulimit
		if ul, err = butil.ParseUlimit(u); err != nil {
			return fmt.Errorf("ulimit option %q requires name=SOFT:HARD, failed to be parsed: %w", u, err)
		}
		g.AddProcessRlimits("RLIMIT_"+strings.ToUpper(ul.Name), uint64(ul.Hard), uint64(ul.Soft))
	}
	return nil
}

// setupSpecialMountSpecChanges creates special mounts for depending
// on the namespaces - on AIX, the chroot package takes care of them
func setupSpecialMountSpecChanges(spec *specs.Spec, _ string) ([]specs.Mount, error) {
	return spec.Mounts, nil
}

// If this succeeded, the caller would be expected to, after the command which
// uses the mount exits, clean up the overlay filesystem (if we returned one),
// unmount the mounted filesystem (if we provided the path to its mountpoint)
// and remove its mountpoint, unmount the image (if we mounted one), and
// release the lock (if we took one).
func (b *Builder) getCacheMount(ctx context.Context, sys *types.SystemContext, tokens []string, stageMountPoints map[string]internal.StageMountDetails, idMaps IDMaps, workDir, tmpDir string) (*specs.Mount, string, string, string, *lockfile.LockFile, error) {
	cacheMount, mountedImage, intermediateMount, overlayMount, targetLock, err := volumes.GetCacheMount(ctx, sys, tokens, b.store, b.MountLabel, stageMountPoints, idMaps.uidmap, idMaps.gidmap, workDir, tmpDir)
	if err != nil {
		return nil, "", "", "", nil, err
	}
	return &cacheMount, mountedImage, intermediateMount, overlayMount, targetLock, nil
}

func (b *Builder) runSetupVolumeMounts(_ string, volumeMounts []string, optionMounts []specs.Mount, _ IDMaps) (mounts []specs.Mount, overlayDirs []string, err error) {
	addMount := func(m specs.Mount) error {
		if m.Type != define.TypeBind && m.Type != "rbind" {
			return fmt.Errorf("mounting %q: mount type %q is not supported on AIX", m.Destination, m.Type)
		}
		// The options are converted when it is mounted, but fail early.
		if _, err := namefs.Options(m.Options); err != nil {
			return fmt.Errorf("mounting %q: %w", m.Destination, err)
		}
		m.Type = define.TypeBind
		mounts = append(mounts, m)
		return nil
	}

	// Bind mount volumes specified for this particular Run() invocation
	for _, i := range optionMounts {
		logrus.Debugf("setting up mounted volume at %q", i.Destination)
		if err := addMount(i); err != nil {
			return nil, nil, err
		}
	}
	// Bind mount volumes given by the user when the container was created
	for _, i := range volumeMounts {
		spliti := parse.SplitStringWithColonEscape(i)
		if len(spliti) < 2 {
			return nil, nil, fmt.Errorf("invalid volume %q, should be host-dir:ctr-dir[:option]", i)
		}
		var options []string
		if len(spliti) > 2 {
			options = strings.Split(spliti[2], ",")
		}
		source := strings.ReplaceAll(spliti[0], "\\:", ":")
		destination := strings.ReplaceAll(spliti[1], "\\:", ":")
		if err := addMount(specs.Mount{Source: source, Destination: destination, Type: define.TypeBind, Options: options}); err != nil {
			return nil, nil, err
		}
	}
	return mounts, nil, nil
}

func setupCapabilities(_ *generate.Generator, _, _, _ []string) error {
	return nil
}

func runSetupBoundFiles(_ string, bindFiles map[string]string) (mounts []specs.Mount) {
	for dest, src := range bindFiles {
		mounts = append(mounts, specs.Mount{
			Source:      src,
			Destination: dest,
			Type:        define.TypeBind,
			Options:     []string{bind.NoBindOption},
		})
	}
	return mounts
}

// DefaultNamespaceOptions returns the default namespace settings.  AIX has no
// namespaces that could be created for a command, so everything is the host's.
func DefaultNamespaceOptions() (define.NamespaceOptions, error) {
	return define.NamespaceOptions{
		{Name: string(specs.CgroupNamespace), Host: true},
		{Name: string(specs.IPCNamespace), Host: true},
		{Name: string(specs.MountNamespace), Host: false},
		{Name: string(specs.NetworkNamespace), Host: true},
		{Name: string(specs.PIDNamespace), Host: true},
		{Name: string(specs.UserNamespace), Host: true},
		{Name: string(specs.UTSNamespace), Host: true},
	}, nil
}

// getNetworkInterface creates the network interface
func getNetworkInterface(_ storage.Store) (nettypes.ContainerNetwork, error) {
	return nil, nil
}

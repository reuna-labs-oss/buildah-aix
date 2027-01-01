package buildah

import (
	"os"
	"testing"

	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/buildah/define"
	"go.podman.io/storage/pkg/mount"
)

func TestCheckRunOptions(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs to be root")
	}
	check := func(change func(b *Builder, o *RunOptions)) error {
		namespaces, err := DefaultNamespaceOptions()
		require.NoError(t, err)
		b := &Builder{NamespaceOptions: namespaces, CommonBuildOpts: &define.CommonBuildOptions{ShmSize: "64m", SeccompProfilePath: "unconfined"}}
		o := RunOptions{}
		change(b, &o)
		return b.checkRunOptions(IsolationChroot, o)
	}
	assert.NoError(t, check(func(*Builder, *RunOptions) {}))
	for name, change := range map[string]func(b *Builder, o *RunOptions){
		"network policy":  func(_ *Builder, o *RunOptions) { o.ConfigureNetwork = NetworkDisabled },
		"builder network": func(b *Builder, _ *RunOptions) { b.ConfigureNetwork = NetworkDisabled },
		"PID namespace": func(b *Builder, _ *RunOptions) {
			b.NamespaceOptions.AddOrReplace(NamespaceOption{Name: string(specs.PIDNamespace)})
		},
		"namespace to join": func(_ *Builder, o *RunOptions) {
			o.NamespaceOptions = NamespaceOptions{{Name: string(specs.IPCNamespace), Host: true, Path: "/x"}}
		},
		"ID maps":            func(b *Builder, _ *RunOptions) { b.IDMappingOptions.UIDMap = []specs.LinuxIDMapping{{Size: 1}} },
		"added capability":   func(_ *Builder, o *RunOptions) { o.AddCapabilities = []string{"CAP_SYS_ADMIN"} },
		"builder capability": func(b *Builder, _ *RunOptions) { b.Capabilities = []string{"CAP_SYS_ADMIN"} },
		"device":             func(_ *Builder, o *RunOptions) { o.DeviceSpecs = []string{"/dev/hdisk0"} },
		"memory":             func(b *Builder, _ *RunOptions) { b.CommonBuildOpts.Memory = 1 },
		"CPU":                func(b *Builder, _ *RunOptions) { b.CommonBuildOpts.CPUSetCPUs = "0" },
		"cgroup":             func(b *Builder, _ *RunOptions) { b.CommonBuildOpts.CgroupParent = "/x" },
		"no new privileges":  func(b *Builder, _ *RunOptions) { b.CommonBuildOpts.NoNewPrivileges = true },
		"seccomp":            func(b *Builder, _ *RunOptions) { b.CommonBuildOpts.SeccompProfilePath = "/x.json" },
		"AppArmor":           func(b *Builder, _ *RunOptions) { b.CommonBuildOpts.ApparmorProfile = "x" },
	} {
		assert.ErrorContains(t, check(change), "not supported on AIX", name)
	}
	for _, isolation := range []define.Isolation{IsolationOCI, IsolationOCIRootless} {
		b := &Builder{CommonBuildOpts: &define.CommonBuildOptions{}}
		assert.ErrorContains(t, b.checkRunOptions(isolation, RunOptions{}), "not supported on AIX")
	}
}

func TestRemoveBundle(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs to be root")
	}
	volume, bundle := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(volume+"/precious", nil, 0o644))
	require.NoError(t, os.Mkdir(bundle+"/mnt", 0o755))
	require.NoError(t, mount.Mount(volume, bundle+"/mnt", "namefs", "rw"))
	assert.ErrorContains(t, removeBundle(bundle), bundle+"/mnt")
	assert.FileExists(t, volume+"/precious")
	require.NoError(t, mount.Unmount(bundle+"/mnt"))
	require.NoError(t, removeBundle(bundle))
	assert.NoDirExists(t, bundle)
	assert.FileExists(t, volume+"/precious")
}

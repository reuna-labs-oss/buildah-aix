package parse //nolint:revive,nolintlint

import (
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/buildah/define"
)

func TestCheckAIXOptions(t *testing.T) {
	t.Parallel()
	check := func(args ...string) error {
		fs := pflag.NewFlagSet("testme", pflag.PanicOnError)
		for _, name := range []string{"cgroupns", "ipc", "network", "pid", "userns", "uts", "cgroup-parent", "cpuset-cpus", "hostname", "memory", "runtime", "shm-size", "volume"} {
			fs.String(name, "default", "")
		}
		fs.Uint64("cpu-shares", 0, "")
		fs.StringSlice("cap-add", nil, "")
		fs.StringSlice("cap-drop", nil, "")
		fs.StringArray("device", nil, "")
		fs.StringArray("security-opt", nil, "")
		require.NoError(t, fs.Parse(args))
		return checkAIXOptions(fs.Lookup)
	}

	for _, ok := range []string{
		"", "--network=host", "--userns=host", "--pid=host", "--volume=/a:/b",
		"--security-opt=seccomp=unconfined", "--security-opt=label=disable",
	} {
		assert.NoError(t, check(strings.Fields(ok)...), ok)
	}
	for _, bad := range []string{
		"--network=none", "--network=private", "--network=", "--userns=auto", "--ipc=private", "--cgroupns=private",
		"--memory=1g", "--cpu-shares=2", "--cpuset-cpus=0", "--cgroup-parent=/x", "--shm-size=1m",
		"--cap-add=CAP_CHOWN", "--cap-drop=all", "--device=/dev/hdisk0", "--hostname=x", "--runtime=runc",
		"--security-opt=no-new-privileges", "--security-opt=seccomp=/etc/seccomp.json", "--security-opt=label=type:x",
	} {
		err := check(bad)
		if assert.Error(t, err, bad) {
			name, _, _ := strings.Cut(bad, "=")
			assert.ErrorContains(t, err, name)
			assert.ErrorContains(t, err, "not supported on AIX")
		}
	}
}

func TestIsolationForPlatform(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		goos, isolation string
		want            define.Isolation
		err             string
	}{
		{"linux", "oci", define.IsolationOCI, ""},
		{"linux", "default", define.IsolationOCI, ""},
		{"linux", "Rootless", define.IsolationOCIRootless, ""},
		{"linux", "chroot", define.IsolationChroot, ""},
		{"linux", "wpar", 0, "unrecognized"},
		{"aix", "chroot", define.IsolationChroot, ""},
		{"aix", "default", define.IsolationChroot, ""},
		{"aix", "oci", 0, "not supported on AIX"},
		{"aix", "rootless", 0, "not supported on AIX"},
		{"aix", "wpar", 0, "unrecognized"},
	} {
		got, err := isolationForPlatform(tc.goos, tc.isolation)
		if tc.err != "" {
			assert.ErrorContains(t, err, tc.err, "%+v", tc)
			continue
		}
		require.NoError(t, err, "%+v", tc)
		assert.Equal(t, tc.want, got, "%+v", tc)
	}
}

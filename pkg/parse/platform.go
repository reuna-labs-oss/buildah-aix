package parse //nolint:revive,nolintlint

import (
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/pflag"
)

// CheckPlatformOptions returns an error if an option was used that asks for
// something which commands that we run can't have on this platform.
func CheckPlatformOptions(findFlagFunc func(name string) *pflag.Flag) error {
	if runtime.GOOS == "aix" {
		return checkAIXOptions(findFlagFunc)
	}
	return nil
}

// checkAIXOptions knows the options of "build", "from" and "run" which make no
// sense when commands are run with chroot isolation, which is the only type of
// isolation on AIX.  They are refused, because ignoring one of them would mean
// running a command with fewer restrictions than asked for.
func checkAIXOptions(findFlagFunc func(name string) *pflag.Flag) error {
	refuse := func(name, reason string) error {
		return fmt.Errorf("--%s=%s is not supported on AIX: %s", name, findFlagFunc(name).Value.String(), reason)
	}
	changed := func(name string) bool {
		flag := findFlagFunc(name)
		return flag != nil && flag.Changed
	}

	for _, name := range []string{"cgroupns", "ipc", "network", "pid", "userns", "uts"} {
		if changed(name) && findFlagFunc(name).Value.String() != "host" {
			return refuse(name, `commands always use the namespace of the host, only "host" is accepted`)
		}
	}
	for _, option := range []struct {
		reason string
		names  []string
	}{
		{"there are no user namespaces", []string{"userns-uid-map", "userns-gid-map", "userns-uid-map-user", "userns-gid-map-group"}},
		{"there are no control groups", []string{"cgroup-parent", "cpu-period", "cpu-quota", "cpu-shares", "cpuset-cpus", "cpuset-mems", "memory", "memory-swap"}},
		{"there are no Linux capabilities", []string{"cap-add", "cap-drop"}},
		{"commands only get /dev/null, /dev/zero, /dev/random and /dev/urandom", []string{"cdi-config-dir", "device", "shm-size"}},
		{"commands use the host name of the host", []string{"hostname"}},
		{"commands are not run using an OCI runtime", []string{"hooks-dir", "runtime", "runtime-flag"}},
	} {
		for _, name := range option.names {
			if changed(name) {
				return refuse(name, option.reason)
			}
		}
	}
	if changed("security-opt") {
		values, ok := findFlagFunc("security-opt").Value.(pflag.SliceValue)
		if !ok {
			return refuse("security-opt", "unable to check its values")
		}
		for _, value := range values.GetSlice() {
			// Turning off what isn't there is fine.
			if !slices.Contains([]string{"apparmor=unconfined", "label=disable", "seccomp=unconfined"}, value) && !strings.HasPrefix(value, "unmask=") {
				return fmt.Errorf("--security-opt=%s is not supported on AIX: it has no equivalent", value)
			}
		}
	}
	return nil
}

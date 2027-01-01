//go:build aix

package mountinfo

import (
	"fmt"
	"os"
	"os/exec"
)

// parseMountTable runs mount(8) and applies the optional filter. There is no
// other way to get the mount table without cgo: AIX has no /proc/mounts, and
// x/sys/unix has no mntctl(2).
func parseMountTable(filter FilterFunc) ([]*Info, error) {
	cmd := exec.Command("/usr/sbin/mount")
	cmd.Env = append(os.Environ(), "LC_ALL=C") // the names of the months depend on the locale
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("mountinfo: /usr/sbin/mount: %w", err)
	}
	return parseMountOutput(out, filter)
}

// mounted looks path up in the mount table. Comparing st_dev with the parent's,
// as other platforms do, would miss namefs mounts of the same file system.
func mounted(path string) (bool, error) {
	path, err := normalizePath(path)
	if err != nil {
		return false, err
	}
	return mountedByMountinfo(path)
}

func mountOf(path string) (*Info, error) {
	return mountOfByParentsSlow(path)
}

func submounts(path string) ([]*Info, error) {
	return submountsByPrefixSlow(path)
}

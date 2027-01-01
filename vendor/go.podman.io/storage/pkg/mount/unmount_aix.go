//go:build aix

package mount

import (
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// unmount runs umount(8): umount(2) only accepts block devices on AIX, and
// fails with ENOTBLK for a namefs mount.
func unmount(target string, _ int) error {
	var err error
	for range 20 {
		var out []byte
		out, err = localeC(exec.Command("/usr/sbin/umount", target)).CombinedOutput()
		if err == nil || isNotMounted(string(out)) {
			// Ignore "not mounted", as on the other platforms.
			return nil
		}
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		if !strings.Contains(string(out), "busy") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return &mountError{op: "umount", target: target, err: err}
}

// isNotMounted recognizes "0506-347 Cannot find anything to unmount." and, as
// it is worded in the C locale, "Could not find anything to unmount".
func isNotMounted(output string) bool {
	return strings.Contains(output, "0506-347") || strings.Contains(output, "find anything to unmount")
}

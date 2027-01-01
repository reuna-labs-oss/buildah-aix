//go:build aix

package mount

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// mount makes a namefs mount, the AIX counterpart of a bind mount. There is no
// wrapper for the system call in x/sys/unix, so it runs mount(8).
func mount(device, target, mType string, _ uintptr, data string) error {
	switch mType {
	case "namefs", "bind", "rbind":
	default:
		return &mountError{op: "mount", source: device, target: target, data: data, err: fmt.Errorf("file system type %q is not supported on AIX", mType)}
	}
	args := []string{"-v", "namefs"}
	if data != "" {
		args = append(args, "-o", data)
	}
	args = append(args, device, target)
	if out, err := localeC(exec.Command("/usr/sbin/mount", args...)).CombinedOutput(); err != nil {
		return &mountError{op: "mount", source: device, target: target, data: data, err: fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))}
	}
	return nil
}

// localeC makes cmd print its messages in the form we look for.
func localeC(cmd *exec.Cmd) *exec.Cmd {
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd
}

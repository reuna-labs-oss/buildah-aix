// Package namefs holds the rules for mounts which the chroot isolation makes
// with namefs, the AIX counterpart of a bind mount.  It contains nothing that
// only compiles on AIX, so that the rules can be tested on other platforms.
package namefs

import (
	"fmt"
	"path"
	"strings"

	"go.podman.io/buildah/bind"
)

// HostDirs are mounted read-only from the host into every container: AIX
// programs depend on libraries under /usr which have to match the kernel.
var HostDirs = []string{"/usr", "/opt"}

// Options converts the options of a bind mount to options for a namefs mount.
// It returns an error for those which namefs has no equivalent for.
func Options(options []string) ([]string, error) {
	var readOnly, nosuid, nodev, noexec bool
	for _, option := range options {
		switch option {
		case "ro":
			readOnly = true
		case "rw":
			readOnly = false
		case "nosuid":
			nosuid = true
		case "suid":
			nosuid = false
		case "nodev":
			nodev = true
		case "dev":
			nodev = false
		case "noexec":
			noexec = true
		case "exec":
			noexec = false
		case "", "bind", "rbind", bind.NoBindOption:
			// This is what namefs does.
		case "private", "rprivate", "shared", "rshared", "slave", "rslave", "unbindable", "runbindable":
			// There is one mount table, and nothing to propagate.
		case "z", "Z":
			// Labels are ignored wherever SELinux is not in use.
		default:
			return nil, fmt.Errorf("mount option %q is not supported on AIX", option)
		}
	}
	result := []string{"rw"}
	if readOnly {
		result[0] = "ro"
	}
	for _, flag := range []struct {
		set  bool
		name string
	}{{nosuid, "nosuid"}, {nodev, "nodev"}, {noexec, "noexec"}} {
		if flag.set {
			result = append(result, flag.name)
		}
	}
	return result, nil
}

// CheckDestination returns an error if nothing can be mounted at destination,
// an absolute path in the container, because that is in a directory which comes
// from the host or which is set up for every container.
func CheckDestination(destination string) error {
	destination = path.Clean("/" + destination)
	if destination == "/" {
		return fmt.Errorf("mounting over the root directory is not supported on AIX")
	}
	for _, dir := range append([]string{"/dev", "/proc"}, HostDirs...) {
		if destination == dir || strings.HasPrefix(destination, dir+"/") {
			return fmt.Errorf("mounting at %q is not supported on AIX: %q is the host's or is set up by buildah", destination, dir)
		}
	}
	return nil
}

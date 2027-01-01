//go:build !windows

package util //nolint:revive,nolintlint

import (
	"bytes"
	"runtime"

	"golang.org/x/sys/unix"
)

func ReadKernelVersion() (string, error) {
	var uname unix.Utsname
	if err := unix.Uname(&uname); err != nil {
		return "", err
	}
	n := bytes.IndexByte(uname.Release[:], 0)
	release := string(uname.Release[:n])
	if runtime.GOOS == "aix" {
		// The release is only the second part of "7.2".
		n := bytes.IndexByte(uname.Version[:], 0)
		release = string(uname.Version[:n]) + "." + release
	}
	return release, nil
}

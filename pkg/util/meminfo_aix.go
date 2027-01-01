package util //nolint:revive,nolintlint

import (
	"fmt"
	"os"
	"os/exec"

	"go.podman.io/storage/pkg/system"
)

// ReadMemInfo returns information about the memory and swap space of the host.
func ReadMemInfo() (*system.MemInfo, error) {
	out, err := hostCommand("/usr/bin/vmstat", "-v")
	if err != nil {
		return nil, err
	}
	var info system.MemInfo
	if info.MemTotal, info.MemFree, err = parseAIXVmstat(out); err != nil {
		return nil, err
	}
	if out, err = hostCommand("/usr/sbin/lsps", "-s"); err != nil {
		return nil, err
	}
	if info.SwapTotal, info.SwapFree, err = parseAIXLsps(out); err != nil {
		return nil, err
	}
	return &info, nil
}

// hostCommand runs a command of the operating system, for what can't be asked
// from the kernel without cgo.
func hostCommand(path string, args ...string) (string, error) {
	cmd := exec.Command(path, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("running %s: %w", path, err)
	}
	return string(out), nil
}

//go:build !aix

package util //nolint:revive,nolintlint

import "go.podman.io/storage/pkg/system"

// ReadMemInfo returns information about the memory and swap space of the host.
func ReadMemInfo() (*system.MemInfo, error) {
	return system.ReadMemInfo()
}

//go:build !linux && !(freebsd && cgo) && !aix

package mount

func mount(device, target, mType string, flag uintptr, data string) error {
	panic("Not implemented")
}

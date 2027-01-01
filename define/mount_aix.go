//go:build aix

package define

const (
	// TypeBind is the type for mounting host dir.  The chroot package makes
	// these mounts with namefs, the AIX counterpart of a bind mount.
	TypeBind = "bind"

	// TempDir is the default for storing temporary files
	TempDir = "/var/tmp"
)

// BindOptions are mount options for bind mounts on AIX.
var BindOptions = []string{"bind"}

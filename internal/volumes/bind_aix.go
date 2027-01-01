package volumes

import (
	"fmt"
	"os"
	"path/filepath"

	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/sirupsen/logrus"
	"go.podman.io/storage/pkg/mount"
)

// bindFromChroot creates a uniquely-named temporary directory or file under
// "tmp" and mounts "path", which is relative to "root", on it, returning the
// path of the temporary file or directory.  The caller is responsible for
// unmounting and removing the temporary.
//
// Only a path can be mounted on AIX, not a descriptor, so if something else
// replaces a part of "path" with a symbolic link while it is being mounted, we
// can only notice that afterward.
func bindFromChroot(root, path, tmp string) (_ string, err error) {
	source, err := securejoin.SecureJoin(root, path)
	if err != nil {
		return "", fmt.Errorf("resolving %q under %q: %w", path, root, err)
	}
	st, err := os.Stat(source)
	if err != nil {
		return "", fmt.Errorf("checking if %q under %q was a directory: %w", path, root, err)
	}

	var dest string
	if st.IsDir() {
		if dest, err = os.MkdirTemp(tmp, "bind"); err != nil {
			return "", fmt.Errorf("creating a bind target directory: %w", err)
		}
	} else {
		destF, err := os.CreateTemp(tmp, "bind")
		if err != nil {
			return "", fmt.Errorf("creating a bind target non-directory: %w", err)
		}
		destF.Close()
		dest = destF.Name()
	}
	mounted := false
	defer func() {
		if err == nil {
			return
		}
		if mounted {
			if err := mount.Unmount(dest); err != nil {
				logrus.Errorf("unmounting bound target %q: %v", dest, err)
				return
			}
		}
		if err := os.Remove(dest); err != nil {
			logrus.Debugf("removing bind target %q: %v", dest, err)
		}
	}()

	if err := mount.ForceMount(source, dest, "namefs", ""); err != nil {
		return "", fmt.Errorf("mounting %q under %q: %w", path, root, err)
	}
	mounted = true

	st2, err := os.Stat(dest)
	if err != nil {
		return "", fmt.Errorf("checking newly-mounted %q: %w", dest, err)
	}
	if again, err := securejoin.SecureJoin(root, path); err != nil || again != source || !os.SameFile(st, st2) {
		return "", fmt.Errorf("%q under %q was replaced while mounting it", filepath.Clean(path), root)
	}
	return dest, nil
}

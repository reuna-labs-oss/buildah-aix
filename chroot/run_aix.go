//go:build aix

package chroot

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/sirupsen/logrus"
	"go.podman.io/buildah/internal/namefs"
	"go.podman.io/storage/pkg/mount"
	"go.podman.io/storage/pkg/reexec"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// AIX has no mount namespaces, and no way to have a process killed when its
// parent dies.  The mounts for a command are visible to the whole system, so
// RunUsingChrootContext() makes them itself, rather than in a subprocess, and
// stays around to remove them when the command exits.
//
// They are not made in the container's root filesystem, but in a namefs view of
// it under the bundle directory.  If this process is killed and they are left
// behind, the root filesystem can still be removed without following a mount
// point into a volume.

const (
	// runUsingChrootExecCommand is a command we use as a key for reexec
	runUsingChrootExecCommand = "buildah-chroot-exec"

	// outputDelay is how long to wait for the end of the command's output once
	// the command has exited.  Only a process that left the command's process
	// group can still hold it open.
	outputDelay = 10 * time.Second
)

// devices are the only device nodes in a container.
var devices = []string{"null", "zero", "random", "urandom"}

var rlimitsMap = map[string]int{
	"RLIMIT_AS":     syscall.RLIMIT_AS,
	"RLIMIT_CORE":   syscall.RLIMIT_CORE,
	"RLIMIT_CPU":    syscall.RLIMIT_CPU,
	"RLIMIT_DATA":   syscall.RLIMIT_DATA,
	"RLIMIT_FSIZE":  syscall.RLIMIT_FSIZE,
	"RLIMIT_NOFILE": syscall.RLIMIT_NOFILE,
	"RLIMIT_NPROC":  9, // from <sys/resource.h>, missing in syscall
	"RLIMIT_RSS":    5, // from <sys/resource.h>, missing in syscall
	"RLIMIT_STACK":  syscall.RLIMIT_STACK,
}

func init() {
	reexec.Register(runUsingChrootExecCommand, runUsingChrootExecMain)
}

// RunUsingChroot() calls RunUsingChrootContext() with context.TODO().
//
//go:fix inline
func RunUsingChroot(spec *specs.Spec, bundlePath, homeDir string, stdin io.Reader, stdout, stderr io.Writer, noPivot bool) (err error) {
	return RunUsingChrootContext(context.TODO(), spec, bundlePath, homeDir, stdin, stdout, stderr, noPivot)
}

// RunUsingChrootContext runs a chrooted process, using some of the settings from the
// passed-in spec, and using the specified bundlePath to hold temporary files,
// directories, and mountpoints.  The caller must not remove bundlePath while
// anything is mounted under it.
func RunUsingChrootContext(ctx context.Context, spec *specs.Spec, bundlePath, homeDir string, stdin io.Reader, stdout, stderr io.Writer, _ bool) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if spec.Process.Terminal {
		return errors.New("allocating a pseudo-terminal is not supported on AIX")
	}
	if !hasEnv(spec.Process.Env, "HOME") {
		spec.Process.Env = append(spec.Process.Env, "HOME="+homeDir)
	}
	if _, err := parseRlimits(spec); err != nil {
		return err
	}

	// From here on, a signal must not end this process before it has removed
	// its mounts.
	interrupted := make(chan os.Signal, 100)
	signal.Notify(interrupted, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(interrupted)

	root, undoMounts, err := setupMounts(spec, bundlePath)
	defer func() {
		if undoErr := undoMounts(); undoErr != nil {
			err = errors.Join(err, undoErr)
		}
		if err == nil {
			// Don't let a signal that we had no use for get lost.
			err = checkInterrupted(ctx, interrupted)
		}
	}()
	if err != nil {
		return err
	}
	return runInRoot(ctx, spec, root, stdin, stdout, stderr, interrupted)
}

// setupMounts puts together the directory tree that the command will see as its
// root directory.  The returned function removes all of the mounts it made, and
// has to be called even if setupMounts returns an error.
func setupMounts(spec *specs.Spec, bundlePath string) (root string, undo func() error, err error) {
	var mounted []string
	undo = func() error {
		var errs []error
		for i := len(mounted) - 1; i >= 0; i-- {
			if err := mount.Unmount(mounted[i]); err != nil {
				errs = append(errs, err)
			}
		}
		if len(errs) > 0 {
			return fmt.Errorf("cleaning up mounts, possibly still in use by a process that the command left running: %w", errors.Join(errs...))
		}
		return nil
	}
	namefsMount := func(source, target string, options ...string) error {
		if err := mount.ForceMount(source, target, "namefs", strings.Join(options, ",")); err != nil {
			return err
		}
		mounted = append(mounted, target)
		return nil
	}

	dev := filepath.Join(bundlePath, "dev")
	if err := makeDevices(dev); err != nil {
		return "", undo, err
	}
	root = filepath.Join(bundlePath, "rootfs")
	if err := os.Mkdir(root, 0o700); err != nil {
		return "", undo, err
	}
	// Device nodes that are part of the image do not work, as in a container.
	if err := namefsMount(spec.Root.Path, root, "rw", "nodev"); err != nil {
		return "", undo, err
	}
	for _, dir := range namefs.HostDirs {
		if entries, err := os.ReadDir(filepath.Join(spec.Root.Path, dir)); err == nil && len(entries) > 0 {
			logrus.Warnf("the contents of %q in the image are not visible to the command, which sees the host's %q", dir, dir)
		}
		// Setuid programs trust files in /etc, which here come from the image.
		if err := namefsMount(dir, filepath.Join(root, dir), "ro", "nosuid", "nodev"); err != nil {
			return "", undo, err
		}
	}
	if err := namefsMount("/proc", filepath.Join(root, "proc"), "rw", "nosuid", "nodev"); err != nil {
		return "", undo, err
	}
	if err := namefsMount(dev, filepath.Join(root, "dev"), "rw", "nosuid"); err != nil {
		return "", undo, err
	}

	for _, m := range spec.Mounts {
		if m.Type != "bind" {
			return "", undo, fmt.Errorf("mounting %q: mount type %q is not supported on AIX", m.Destination, m.Type)
		}
		options, err := namefs.Options(m.Options)
		if err != nil {
			return "", undo, fmt.Errorf("mounting %q: %w", m.Destination, err)
		}
		// Look up the mount point in the root filesystem itself, where the
		// caller created it, so that symbolic links in the image can't lead
		// out of it, or into one of the directories that we just mounted.
		target, err := securejoin.SecureJoin(spec.Root.Path, m.Destination)
		if err != nil {
			return "", undo, fmt.Errorf("resolving mount point %q: %w", m.Destination, err)
		}
		relative, err := filepath.Rel(spec.Root.Path, target)
		if err != nil {
			return "", undo, fmt.Errorf("resolving mount point %q: %w", m.Destination, err)
		}
		if err := namefs.CheckDestination(relative); err != nil {
			return "", undo, err
		}
		if err := namefsMount(m.Source, filepath.Join(root, relative), options...); err != nil {
			return "", undo, err
		}
	}
	return root, undo, nil
}

// makeDevices creates a directory with the device nodes for a container.
func makeDevices(dir string) error {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil { // the umask may have been applied
		return err
	}
	for _, name := range devices {
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join("/dev", name), &st); err != nil {
			return fmt.Errorf("checking device %q: %w", name, err)
		}
		node := filepath.Join(dir, name)
		if err := unix.Mknod(node, unix.S_IFCHR|0o666, int(st.Rdev)); err != nil {
			return fmt.Errorf("creating device %q: %w", name, err)
		}
		if err := os.Chmod(node, 0o666); err != nil {
			return err
		}
	}
	return nil
}

// runInRoot runs the command and waits for it.
func runInRoot(ctx context.Context, spec *specs.Spec, root string, stdin io.Reader, stdout, stderr io.Writer, interrupted <-chan os.Signal) error {
	// Default to using stdin/stdout/stderr if we weren't passed objects to use.
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}

	// Create a pipe for passing configuration down to the next process.
	preader, pwriter, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("creating configuration pipe: %w", err)
	}
	defer preader.Close()
	defer pwriter.Close()
	config, err := json.Marshal(runUsingChrootExecSubprocOptions{Process: spec.Process, Root: root})
	if err != nil {
		return fmt.Errorf("encoding configuration for %q: %w", runUsingChrootExecCommand, err)
	}

	cmd := reexec.Command(append([]string{runUsingChrootExecCommand}, spec.Process.Args...)...)
	cmd.Dir = "/"
	cmd.Env = []string{}
	cmd.ExtraFiles = []*os.File{preader}
	cmd.Stdin = stdin

	// A command in a process group of its own can be stopped together with
	// everything that it started.  One that uses our terminal has to stay in
	// our process group to be allowed to read from it.
	interactive := false
	if f, ok := stdin.(*os.File); ok {
		interactive = term.IsTerminal(int(f.Fd()))
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: !interactive}
	kill := func() {
		pid := cmd.Process.Pid
		if !interactive {
			pid = -pid
		}
		if err := unix.Kill(pid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
			logrus.Warnf("stopping process %d: %v", pid, err)
		}
	}

	var outputs outputRelay
	defer outputs.close()
	if cmd.Stdout, err = outputs.file(stdout); err != nil {
		return err
	}
	if cmd.Stderr, err = outputs.file(stderr); err != nil {
		return err
	}

	// Don't start the command if we were already told to stop.
	if err := checkInterrupted(ctx, interrupted); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting %q: %w", runUsingChrootExecCommand, err)
	}
	outputs.closeWriters()
	preader.Close()
	go func() {
		// A failure means that the process is gone, and Wait() tells why.
		_, _ = io.Copy(pwriter, bytes.NewReader(config))
		pwriter.Close()
	}()

	var stoppedBy os.Signal
	exited := make(chan struct{})
	var watcher sync.WaitGroup
	watcher.Go(func() {
		done := ctx.Done()
		for {
			select {
			case s := <-interrupted:
				if interactive && s == syscall.SIGINT {
					continue // the terminal sent it to the command, too
				}
				stoppedBy = s
				kill()
			case <-done:
				done = nil
				kill()
			case <-exited:
				return
			}
		}
	})
	err = cmd.Wait()
	close(exited)
	watcher.Wait()
	if !interactive {
		kill() // whatever the command left running in the background
	}
	outputs.wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if stoppedBy != nil {
		return fmt.Errorf("interrupted by signal %q: %w", stoppedBy, cmp.Or(err, context.Canceled))
	}
	return err
}

func checkInterrupted(ctx context.Context, interrupted <-chan os.Signal) error {
	select {
	case s := <-interrupted:
		return fmt.Errorf("interrupted by signal %q", s)
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

// outputRelay copies the command's output to writers which are not files.
// os/exec could do that, but would wait for background processes to exit.
type outputRelay struct {
	readers, writers []*os.File
	copies           sync.WaitGroup
}

func (o *outputRelay) file(w io.Writer) (*os.File, error) {
	if f, ok := w.(*os.File); ok {
		return f, nil
	}
	preader, pwriter, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("creating output pipe: %w", err)
	}
	o.readers = append(o.readers, preader)
	o.writers = append(o.writers, pwriter)
	o.copies.Go(func() {
		if _, err := io.Copy(w, preader); err != nil && !errors.Is(err, os.ErrClosed) {
			logrus.Errorf("copying output of the command: %v", err)
			_, _ = io.Copy(io.Discard, preader) // don't block the command
		}
	})
	return pwriter, nil
}

func (o *outputRelay) closeWriters() {
	for _, f := range o.writers {
		f.Close()
	}
	o.writers = nil
}

func (o *outputRelay) wait() {
	done := make(chan struct{})
	go func() {
		o.copies.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(outputDelay):
		logrus.Warnf("a process that the command left running still holds its output open")
	}
}

func (o *outputRelay) close() {
	o.closeWriters()
	for _, f := range o.readers {
		f.Close()
	}
	o.copies.Wait()
}

type runUsingChrootExecSubprocOptions struct {
	Process *specs.Process
	Root    string
}

// main() for the subprocess.  It makes its environment look like the one
// described by the configuration, and then executes the intended command.
func runUsingChrootExecMain() {
	// The exit codes are the ones that shells and OCI runtimes use.
	fail := func(code int, format string, args ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
		os.Exit(code)
	}

	// Unpack our configuration.
	var options runUsingChrootExecSubprocOptions
	confPipe := os.NewFile(3, "confpipe")
	if err := json.NewDecoder(confPipe).Decode(&options); err != nil {
		fail(1, "error decoding options: %v", err)
	}
	confPipe.Close()
	process := options.Process
	args := os.Args[1:]
	if process == nil || len(args) == 0 {
		fail(1, "invalid options passed to %s", runUsingChrootExecCommand)
	}

	if err := unix.Chdir(options.Root); err != nil {
		fail(1, "error changing to intended root directory %q: %v", options.Root, err)
	}
	if err := unix.Chroot("."); err != nil {
		fail(1, "error chroot()ing into directory %q: %v", options.Root, err)
	}

	limits, err := parseRlimits(&specs.Spec{Process: process})
	if err != nil {
		fail(1, "error setting process resource limits: %v", err)
	}
	for resource, limit := range limits {
		if err := syscall.Setrlimit(resource, &limit); err != nil {
			fail(1, "error setting process resource limit %d to soft=%d,hard=%d: %v", resource, limit.Cur, limit.Max, err)
		}
	}

	// Try to change to the directory.
	cwd := filepath.Clean("/" + process.Cwd)
	if err := unix.Chdir(cwd); err != nil {
		fail(1, "error changing to working directory %q: %v", cwd, err)
	}

	// Drop privileges.
	gids := make([]int, 0, len(process.User.AdditionalGids))
	for _, gid := range process.User.AdditionalGids {
		gids = append(gids, int(gid))
	}
	if err := unix.Setgroups(gids); err != nil {
		fail(1, "error setting supplemental groups list: %v", err)
	}
	// As root, these set the real, effective and saved IDs.
	if err := unix.Setgid(int(process.User.GID)); err != nil {
		fail(1, "error setting GID: %v", err)
	}
	if err := unix.Setuid(int(process.User.UID)); err != nil {
		fail(1, "error setting UID: %v", err)
	}
	umask := 0o022
	if process.User.Umask != nil {
		umask = int(*process.User.Umask)
	}
	unix.Umask(umask)

	// Set $PATH to the value for the container, so that when args[0] is not an
	// absolute path, we can find it using exec.LookPath().
	os.Unsetenv("PATH")
	for _, env := range process.Env {
		if val, ok := strings.CutPrefix(env, "PATH="); ok {
			os.Setenv("PATH", val)
		}
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		code := 127
		if errors.Is(err, os.ErrPermission) {
			code = 126
		}
		fail(code, "%v", err)
	}
	err = syscall.Exec(path, args, process.Env)
	fail(126, "error executing %q: %v", path, err)
}

// parseRlimits parses the resource limits into the form that the kernel uses.
func parseRlimits(spec *specs.Spec) (map[int]syscall.Rlimit, error) {
	parsed := make(map[int]syscall.Rlimit)
	for _, limit := range spec.Process.Rlimits {
		resource, recognized := rlimitsMap[strings.ToUpper(limit.Type)]
		if !recognized {
			return nil, fmt.Errorf("limit type %q is not supported on AIX", limit.Type)
		}
		// RLIM64_INFINITY is the highest positive number.
		parsed[resource] = syscall.Rlimit{Cur: min(limit.Soft, math.MaxInt64), Max: min(limit.Hard, math.MaxInt64)}
	}
	return parsed, nil
}

func hasEnv(environ []string, name string) bool {
	for _, env := range environ {
		if strings.HasPrefix(env, name+"=") {
			return true
		}
	}
	return false
}

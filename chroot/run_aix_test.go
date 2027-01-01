package chroot

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.podman.io/storage/pkg/mount"
	"go.podman.io/storage/pkg/reexec"
)

func TestMain(m *testing.M) {
	if reexec.Init() {
		return
	}
	os.Exit(m.Run())
}

type testRun struct {
	spec         *specs.Spec
	bundle, root string
	out, err     bytes.Buffer
}

// newTestRun returns a run of a shell script in a root filesystem which has
// nothing but mount points.
func newTestRun(t *testing.T, script string) *testRun {
	if os.Getuid() != 0 {
		t.Skip("needs to be root")
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	r := &testRun{bundle: filepath.Join(tmp, "bundle"), root: filepath.Join(tmp, "root")}
	for _, dir := range []string{r.bundle, r.root, r.root + "/usr", r.root + "/opt", r.root + "/proc", r.root + "/dev", r.root + "/tmp"} {
		require.NoError(t, os.Mkdir(dir, 0o755))
	}
	require.NoError(t, os.Chmod(r.root+"/tmp", 0o1777))
	require.NoError(t, os.Chmod(tmp, 0o755))
	r.spec = &specs.Spec{
		Root:    &specs.Root{Path: r.root},
		Process: &specs.Process{Args: []string{"sh", "-c", script}, Cwd: "/", Env: []string{"PATH=/usr/bin"}},
	}
	t.Cleanup(func() {
		// Everything was unmounted, or else t.TempDir() fails to remove it.
		mounts, err := mount.GetMounts()
		require.NoError(t, err)
		for _, m := range mounts {
			assert.False(t, strings.HasPrefix(m.Mountpoint, tmp), "%q is still mounted", m.Mountpoint)
		}
	})
	return r
}

func (r *testRun) run(ctx context.Context) error {
	return RunUsingChrootContext(ctx, r.spec, r.bundle, "/home/x", strings.NewReader("input\n"), &r.out, &r.err, false)
}

func TestRun(t *testing.T) {
	r := newTestRun(t, `cat; id -u; id -g; id -G; pwd; umask; echo $HOME; ulimit -n; ls /dev; echo x >/dev/null && echo ok; echo error >&2; touch /usr/x`)
	umask := uint32(0o027)
	r.spec.Process.Cwd = "/tmp"
	r.spec.Process.User = specs.User{UID: 1234, GID: 55, AdditionalGids: []uint32{55, 66}, Umask: &umask}
	r.spec.Process.Rlimits = []specs.POSIXRlimit{{Type: "RLIMIT_NOFILE", Soft: 123, Hard: 456}}
	err := r.run(t.Context())
	var exitError *exec.ExitError
	require.ErrorAs(t, err, &exitError) // from touch
	assert.Equal(t, "input\n1234\n55\n55 66\n/tmp\n027\n/home/x\n123\nnull\nrandom\nurandom\nzero\nok\n", r.out.String())
	assert.Contains(t, r.err.String(), "error\n")
}

func TestRunExitStatus(t *testing.T) {
	for script, code := range map[string]int{"exit 0": 0, "exit 42": 42, "exec /nonexistent": 127, "kill -9 $$": -1} {
		err := newTestRun(t, script).run(t.Context())
		if code == 0 {
			assert.NoError(t, err, script)
			continue
		}
		var exitError *exec.ExitError
		if assert.ErrorAs(t, err, &exitError, script) {
			assert.Equal(t, code, exitError.ExitCode(), script)
		}
	}
	r := newTestRun(t, "")
	r.spec.Process.Args = []string{"/nonexistent"}
	var exitError *exec.ExitError
	require.ErrorAs(t, r.run(t.Context()), &exitError)
	assert.Equal(t, 127, exitError.ExitCode())
}

func TestRunMounts(t *testing.T) {
	r := newTestRun(t, `cat /file /ro/f; echo new >/rw/new; echo no >/ro/new; echo no >/file; true`)
	volume := t.TempDir()
	require.NoError(t, os.WriteFile(volume+"/f", []byte("volume\n"), 0o644))
	require.NoError(t, os.WriteFile(r.root+"/file", nil, 0o644))
	require.NoError(t, os.Mkdir(r.root+"/ro", 0o755))
	// A symbolic link in the image is followed inside of the image.
	require.NoError(t, os.Mkdir(r.root+"/real", 0o755))
	require.NoError(t, os.Symlink("/real", r.root+"/rw"))
	r.spec.Mounts = []specs.Mount{
		{Type: "bind", Source: volume + "/f", Destination: "/file", Options: []string{"bind", "ro", "rprivate"}},
		{Type: "bind", Source: volume, Destination: "/ro", Options: []string{"ro"}},
		{Type: "bind", Source: volume, Destination: "/rw", Options: []string{"rw", "z"}},
	}
	require.NoError(t, r.run(t.Context()))
	assert.Equal(t, "volume\nvolume\n", r.out.String())
	entries, err := os.ReadDir(volume)
	require.NoError(t, err)
	assert.Len(t, entries, 2)
	content, err := os.ReadFile(volume + "/f")
	require.NoError(t, err)
	assert.Equal(t, "volume\n", string(content))
}

func TestRunRefusedMounts(t *testing.T) {
	for _, m := range []specs.Mount{
		{Type: "tmpfs", Source: "tmpfs", Destination: "/tmp"},
		{Type: "bind", Source: "/tmp", Destination: "/tmp", Options: []string{"O"}},
		{Type: "bind", Source: "/tmp", Destination: "/usr/local"},
		{Type: "bind", Source: "/tmp", Destination: "/lib/x"},
	} {
		r := newTestRun(t, "echo ran")
		require.NoError(t, os.Symlink("/usr/lib", r.root+"/lib"))
		r.spec.Mounts = []specs.Mount{m}
		assert.ErrorContains(t, r.run(t.Context()), "not supported on AIX", "%+v", m)
		assert.Empty(t, r.out.String())
	}
}

func TestRunStopsEverything(t *testing.T) {
	// A process in the background keeps neither us waiting nor the mounts busy.
	r := newTestRun(t, "sleep 300 & echo started")
	start := time.Now()
	require.NoError(t, r.run(t.Context()))
	assert.Equal(t, "started\n", r.out.String())
	assert.Less(t, time.Since(start), time.Minute)

	r = newTestRun(t, "sleep 300 & sleep 300")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	assert.ErrorIs(t, r.run(ctx), context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Minute)
}

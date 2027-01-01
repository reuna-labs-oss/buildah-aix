package namefs

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want []string }{
		{nil, []string{"rw"}},
		{[]string{"bind", "rprivate", "ro"}, []string{"ro"}},
		{[]string{"ro", "rw"}, []string{"rw"}},
		{[]string{"rw", "z", "shared", "bind"}, []string{"rw"}},
		{[]string{"ro", "noexec", "nodev", "nosuid"}, []string{"ro", "nosuid", "nodev", "noexec"}},
		{[]string{"nosuid", "suid"}, []string{"rw"}},
	} {
		got, err := Options(tc.in)
		require.NoError(t, err, "%q", tc.in)
		assert.Equal(t, tc.want, got, "%q", tc.in)
	}
	for _, option := range []string{"O", "U", "idmap", "upperdir=/x", "size=1m"} {
		_, err := Options([]string{"rw", option})
		assert.ErrorContains(t, err, option)
	}
}

func TestCheckDestination(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"/data", "/etc/hosts", "/run/secrets/id", "/usrlocal", "/optional", "/home/../srv"} {
		assert.NoError(t, CheckDestination(ok), ok)
	}
	for _, bad := range []string{"/", "", "/usr", "/usr/local/lib", "/opt/app", "/proc", "/dev/null", "/home/../usr"} {
		assert.Error(t, CheckDestination(bad), bad)
	}
}

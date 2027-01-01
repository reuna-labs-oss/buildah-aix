package util //nolint:revive,nolintlint

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAIXVmstat(t *testing.T) {
	t.Parallel()
	total, free, err := parseAIXVmstat("              1048576 memory pages\n              1011072 lruable pages\n               504216 free pages\n                    2 memory pools\n")
	require.NoError(t, err)
	assert.Equal(t, int64(4<<30), total)
	assert.Equal(t, int64(504216*4096), free)
	_, _, err = parseAIXVmstat("vmstat: 0551-157 The display interval is not valid.")
	assert.Error(t, err)
}

func TestParseAIXLsps(t *testing.T) {
	t.Parallel()
	total, free, err := parseAIXLsps("Total Paging Space   Percent Used\n      500MB               2%\n")
	require.NoError(t, err)
	assert.Equal(t, int64(500<<20), total)
	assert.Equal(t, int64(490<<20), free)
	_, _, err = parseAIXLsps("")
	assert.Error(t, err)
}

func TestParseElapsed(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]time.Duration{
		"      07:08\n":   7*time.Minute + 8*time.Second,
		"   01:02:03\n":   time.Hour + 2*time.Minute + 3*time.Second,
		"  12-00:00:09\n": 12*24*time.Hour + 9*time.Second,
	} {
		got, err := parseElapsed(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "-", "5", "1-02:03"} {
		_, err := parseElapsed(in)
		assert.Error(t, err, in)
	}
}

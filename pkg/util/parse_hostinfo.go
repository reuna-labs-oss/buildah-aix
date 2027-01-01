package util //nolint:revive,nolintlint

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The functions in this file parse the output of AIX commands.  They are
// compiled on all platforms so that they can be tested on all of them.

var (
	// On other platforms only the test uses these.
	aixPages  = regexp.MustCompile(`(?m)^\s*(\d+) (memory|free) pages\s*$`) //nolint:unused,nolintlint
	aixPaging = regexp.MustCompile(`(?m)^\s*(\d+)MB\s+(\d+)%\s*$`)          //nolint:unused,nolintlint
	elapsed   = regexp.MustCompile(`^(?:(?:(\d+)-)?(\d+):)?(\d+):(\d+)$`)   //nolint:unused,nolintlint
)

// parseAIXVmstat returns total and free memory in bytes from "vmstat -v".
func parseAIXVmstat(out string) (total, free int64, err error) { //nolint:unused,nolintlint // on other platforms only the test uses it
	const pageSize = 4096 // vmstat counts in these, no matter which others are in use
	total, free = -1, -1
	for _, m := range aixPages.FindAllStringSubmatch(out, -1) {
		pages, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return 0, 0, err
		}
		if m[2] == "memory" {
			total = pages * pageSize
		} else {
			free = pages * pageSize
		}
	}
	if total < 0 || free < 0 {
		return 0, 0, fmt.Errorf("unexpected output of vmstat: %q", out)
	}
	return total, free, nil
}

// parseAIXLsps returns total and free paging space in bytes from "lsps -s".
func parseAIXLsps(out string) (total, free int64, err error) { //nolint:unused,nolintlint // on other platforms only the test uses it
	m := aixPaging.FindStringSubmatch(out)
	if m == nil {
		return 0, 0, fmt.Errorf("unexpected output of lsps: %q", out)
	}
	if total, err = strconv.ParseInt(m[1], 10, 64); err != nil {
		return 0, 0, err
	}
	percent, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	total *= 1024 * 1024
	return total, total / 100 * (100 - percent), nil
}

// parseElapsed parses the elapsed time of a process as ps prints it, which is
// [[days-]hours:]minutes:seconds.
func parseElapsed(out string) (time.Duration, error) { //nolint:unused,nolintlint // on other platforms only the test uses it
	m := elapsed.FindStringSubmatch(strings.TrimSpace(out))
	if m == nil {
		return 0, fmt.Errorf("unexpected elapsed time %q", out)
	}
	var result time.Duration
	for i, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute, time.Second} {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.ParseInt(m[i+1], 10, 32)
		if err != nil {
			return 0, err
		}
		result += time.Duration(n) * unit
	}
	return result, nil
}

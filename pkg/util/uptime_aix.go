package util //nolint:revive,nolintlint

import "time"

// ReadUptime returns the time since init was started.
func ReadUptime() (time.Duration, error) {
	out, err := hostCommand("/usr/bin/ps", "-o", "etime=", "-p", "1")
	if err != nil {
		return 0, err
	}
	return parseElapsed(out)
}

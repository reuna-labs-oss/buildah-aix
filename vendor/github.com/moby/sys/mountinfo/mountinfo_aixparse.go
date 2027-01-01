package mountinfo

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
)

// aixMountLine matches the end of a line of AIX's mount(8), which looks like
//
//	  node       mounted        mounted over    vfs       date        options
//	-------- ---------------  ---------------  ------ ------------ ---------------
//	         /dev/hd4         /                jfs2   Dec 31 23:59 rw,log=/dev/hd8
//	         /usr             /var/tmp/c/rootfs/usr namefs Jan 01 00:04 ro,nosuid
//	server   /export          /mnt/nfs         nfs3   Jul 04 12:00
//
// Values longer than their column push the rest of the line to the right.
var aixMountLine = regexp.MustCompile(`^(.*\S)\s+(\S+)\s+[A-Z][a-z]{2} [ 0-9]\d \d\d:\d\d(?:\s+(.*))?$`)

// parseMountOutput parses the output of AIX's mount(8) in the C locale. It is
// not in mountinfo_aix.go so that it can be tested everywhere.
func parseMountOutput(data []byte, filter FilterFunc) ([]*Info, error) {
	_, body, found := bytes.Cut(data, []byte("\n--------"))
	if !found {
		return nil, fmt.Errorf("mountinfo: unexpected output of mount: %q", data)
	}
	_, body, _ = bytes.Cut(body, []byte("\n"))

	var infos []*Info
	for line := range strings.Lines(string(body)) {
		line = strings.TrimRight(line, " \r\n")
		if line == "" {
			continue
		}
		m := aixMountLine.FindStringSubmatch(line)
		if m == nil {
			// Callers decide from this table whether a directory can be
			// removed, so do not skip a mount silently.
			return nil, fmt.Errorf("mountinfo: cannot parse %q", line)
		}
		// Names can contain spaces, but a mount point is absolute.
		i := strings.LastIndex(m[1], " /")
		if i < 0 {
			return nil, fmt.Errorf("mountinfo: cannot parse %q", line)
		}
		source, mountpoint := strings.TrimSpace(m[1][:i]), m[1][i+1:]
		if line[0] != ' ' {
			// The name of an NFS server comes first.
			if _, path, ok := strings.Cut(source, " "); ok {
				source = strings.TrimSpace(path)
			}
		}
		info := &Info{
			Mountpoint: mountpoint,
			FSType:     m[2],
			Source:     source,
			Options:    m[3],
		}

		var skip, stop bool
		if filter != nil {
			skip, stop = filter(info)
		}
		if !skip {
			infos = append(infos, info)
		}
		if stop {
			break
		}
	}
	return infos, nil
}

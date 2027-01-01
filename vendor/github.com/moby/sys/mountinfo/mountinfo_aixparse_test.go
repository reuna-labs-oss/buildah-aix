package mountinfo

import (
	"strings"
	"testing"
)

// Output of /usr/sbin/mount on AIX 7.2, with an NFS mount added.
const aixMountOutput = `  node       mounted        mounted over    vfs       date        options      
-------- ---------------  ---------------  ------ ------------ --------------- 
         /dev/hd4         /                jfs2   Dec 31 23:59 rw,log=/dev/hd8 
         /proc            /proc            procfs Jan 01 00:00 rw              
         /dev/livedump    /var/adm/ras/livedump jfs2   Jan 01 00:00 rw,log=/dev/hd8 
server   /export/home     /mnt/nfs         nfs3   Jul 04 12:00 
longservername.example.com /export/home     /mnt/nfs2        nfs3   Jul 04 12:00 bg,hard,intr
         /usr             /tmp/bfacts/view/usr namefs Jan 01 00:04 ro,nosuid       
         /tmp/bfacts/h    /tmp/bfacts/src/a b namefs Jan 01 00:04 rw              
`

func TestParseAIXMountOutput(t *testing.T) {
	want := []Info{
		{Mountpoint: "/", Source: "/dev/hd4", FSType: "jfs2", Options: "rw,log=/dev/hd8"},
		{Mountpoint: "/proc", Source: "/proc", FSType: "procfs", Options: "rw"},
		{Mountpoint: "/var/adm/ras/livedump", Source: "/dev/livedump", FSType: "jfs2", Options: "rw,log=/dev/hd8"},
		{Mountpoint: "/mnt/nfs", Source: "/export/home", FSType: "nfs3"},
		{Mountpoint: "/mnt/nfs2", Source: "/export/home", FSType: "nfs3", Options: "bg,hard,intr"},
		{Mountpoint: "/tmp/bfacts/view/usr", Source: "/usr", FSType: "namefs", Options: "ro,nosuid"},
		{Mountpoint: "/tmp/bfacts/src/a b", Source: "/tmp/bfacts/h", FSType: "namefs", Options: "rw"},
	}
	got, err := parseMountOutput([]byte(aixMountOutput), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d mounts, want %d", len(got), len(want))
	}
	for i := range want {
		if *got[i] != want[i] {
			t.Errorf("mount %d: got %+v, want %+v", i, *got[i], want[i])
		}
	}

	got, err = parseMountOutput([]byte(aixMountOutput), PrefixFilter("/tmp/bfacts"))
	if err != nil || len(got) != 2 {
		t.Errorf("with a filter: got %d mounts, %v", len(got), err)
	}
}

func TestParseAIXMountOutputErrors(t *testing.T) {
	// A month of another locale must not make a mount disappear.
	localized := strings.Replace(aixMountOutput, "Jan 01 00:04 ro,nosuid", "01 Jan 00:04 ro,nosuid", 1)
	for _, in := range []string{"", "mount: 0506-301 something failed\n", localized} {
		if got, err := parseMountOutput([]byte(in), nil); err == nil {
			t.Errorf("no error for %q, got %d mounts", in, len(got))
		}
	}
}

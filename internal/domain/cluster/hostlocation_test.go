package cluster_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/cluster"
)

func TestParseHostLocations(t *testing.T) {
	t.Parallel()
	in := strings.Join([]string{
		"# what the deployment told",
		"",
		"/var/lib/cactusfs/data1\tk3s-node-1\t/data/k3s/local.volumes/pvc-1_ns_data1",
		"/var/lib/cactusfs/meta\t\t/data/k3s/local.volumes/pvc-2_ns_meta",
		"relative\tk3s-node-1\t/data/x",
		"/var/lib/cactusfs/data2\tk3s node\t/data/y",
		"/var/lib/cactusfs/data3\tk3s-node-1\tdata/z",
		"/var/lib/cactusfs/data4\tk3s-node-1",
		"/var/lib/cactusfs/data5\tdesktop\tC:\\cactusfs\\data5\r",
		"/var/lib/cactusfs/data1\tk3s-node-2\t/data/again",
		"/var/lib/cactusfs/data6\tk3s-node-1\t/data/\x1b[31m",
	}, "\n")
	told, skipped, truncated, err := cluster.ParseHostLocations(strings.NewReader(in))
	if err != nil || truncated {
		t.Fatalf("ParseHostLocations = %v, truncated %v", err, truncated)
	}
	want := map[string]cluster.ToldLocation{
		"/var/lib/cactusfs/data1": {Server: "k3s-node-2", Path: "/data/again"},
		"/var/lib/cactusfs/meta":  {Path: "/data/k3s/local.volumes/pvc-2_ns_meta"},
		"/var/lib/cactusfs/data5": {Server: "desktop", Path: "C:\\cactusfs\\data5"},
	}
	if len(told) != len(want) {
		t.Fatalf("told %v, want %v", told, want)
	}
	for dir, w := range want {
		if told[dir] != w {
			t.Errorf("told[%s] = %+v, want %+v", dir, told[dir], w)
		}
	}
	if !slices.Equal(skipped, []int{5, 6, 7, 8, 11}) {
		t.Errorf("skipped lines %v, want 5 6 7 8 11", skipped)
	}
}

func TestParseHostLocationsBounds(t *testing.T) {
	t.Parallel()
	many := strings.Repeat("/a\ts\t/b\n", cluster.MaxHostLocationsLines+5)
	if _, _, truncated, err := cluster.ParseHostLocations(strings.NewReader(many)); err != nil || !truncated {
		t.Errorf("too many lines: truncated %v, %v", truncated, err)
	}
	long := "/a\ts\t/" + strings.Repeat("b", cluster.MaxHostLocationsBytes) + "\n"
	if told, _, truncated, err := cluster.ParseHostLocations(strings.NewReader(long)); err != nil || !truncated || len(told) != 0 {
		t.Errorf("too many bytes: told %v, truncated %v, %v", told, truncated, err)
	}
	// A line the bound cuts is not read: its path would be another place.
	// The whole line before it is.
	whole := "/whole\ts\t/data/whole\n"
	crossing := "/cut\ts\t/data/k3s/local.volumes/pvc-that-crosses-the-bound\n"
	filler := strings.Repeat("#", cluster.MaxHostLocationsBytes-len(whole)-20) + "\n"
	cut := filler + whole + crossing
	if len(filler)+len(whole) > cluster.MaxHostLocationsBytes || len(cut) <= cluster.MaxHostLocationsBytes {
		t.Fatalf("the test does not cut a line: %d and %d bytes", len(filler)+len(whole), len(cut))
	}
	told, _, truncated, err := cluster.ParseHostLocations(strings.NewReader(cut))
	if err != nil || !truncated || len(told) != 1 || told["/whole"] != (cluster.ToldLocation{Server: "s", Path: "/data/whole"}) {
		t.Errorf("a line cut by the bound: told %v, truncated %v, %v", told, truncated, err)
	}
	tooLongPath := "/a\ts\t/" + strings.Repeat("p", cluster.MaxHostPathBytes) + "\n"
	if told, skipped, _, err := cluster.ParseHostLocations(strings.NewReader(tooLongPath)); err != nil || len(told) != 0 || len(skipped) != 1 {
		t.Errorf("a path too long: told %v, skipped %v, %v", told, skipped, err)
	}
}

func TestLocate(t *testing.T) {
	t.Parallel()
	told := map[string]cluster.ToldLocation{
		"/var/lib/cactusfs/data1": {Server: "k3s-node-1", Path: "/data/k3s/local.volumes/pvc-1"},
		"/var/lib/cactusfs/meta":  {Path: "/data/meta"},
	}
	volume := cluster.Filesystem{Type: "xfs", Device: "/dev/sdb1", MountPoint: "/var/lib/cactusfs/data2", SourcePath: "/k3s/local.volumes/pvc-2"}
	layer := cluster.Filesystem{Type: "overlay", Device: "overlay", MountPoint: "/"}
	tests := map[string]struct {
		dir      string
		fs       cluster.Filesystem
		hostView bool
		want     cluster.HostLocation
	}{
		"told, with its server":                      {"/var/lib/cactusfs/data1", volume, false, cluster.HostLocation{Source: "deployment", Server: "k3s-node-1", Path: "/data/k3s/local.volumes/pvc-1"}},
		"told, without a server: the host label":     {"/var/lib/cactusfs/meta", cluster.Filesystem{}, false, cluster.HostLocation{Source: "deployment", Server: "host-a", Path: "/data/meta"}},
		"told wins over the mount and the directory": {"/var/lib/cactusfs/data1", volume, true, cluster.HostLocation{Source: "deployment", Server: "k3s-node-1", Path: "/data/k3s/local.volumes/pvc-1"}},
		"a volume: its device and the path on it":    {"/var/lib/cactusfs/data2", volume, false, cluster.HostLocation{Source: "mount", Server: "host-a", Path: "/k3s/local.volumes/pvc-2", Device: "/dev/sdb1"}},
		"the container's own layer":                  {"/var/lib/cactusfs/data3", layer, false, cluster.HostLocation{Source: "container-layer", Server: "host-a", Device: "overlay"}},
		"the server's own directory":                 {`C:\cactusfs\data`, cluster.Filesystem{}, true, cluster.HostLocation{Source: "directory", Server: "host-a", Path: `C:\cactusfs\data`}},
		"nothing known":                              {"/var/lib/cactusfs/data4", cluster.Filesystem{}, false, cluster.HostLocation{}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := cluster.Locate(tt.dir, tt.fs, told, tt.hostView, "host-a"); got != tt.want {
				t.Errorf("Locate = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func FuzzParseHostLocations(f *testing.F) {
	f.Add("/a\tserver\t/b\n# c\n\n/d\t\tC:\\e\n")
	f.Add("/a\tser ver\t/b\x00\n")
	f.Fuzz(func(t *testing.T, in string) {
		told, _, _, err := cluster.ParseHostLocations(strings.NewReader(in))
		if err != nil {
			return
		}
		lines := strings.Split(strings.ReplaceAll(in, "\r", ""), "\n")
		for dir, loc := range told {
			for _, p := range []string{dir, loc.Path} {
				absolute := strings.HasPrefix(p, "/") || (len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/'))
				if !absolute || len(p) > cluster.MaxHostPathBytes || strings.ContainsAny(p, "\t\n\r\x00") {
					t.Fatalf("a told path %q breaks the bounds", p)
				}
			}
			if len(loc.Server) > cluster.MaxHostServerBytes || strings.ContainsAny(loc.Server, " \t\n\r\x00") {
				t.Fatalf("a told server %q breaks the bounds", loc.Server)
			}
			// Every location is a whole line of what was given.
			if !slices.Contains(lines, dir+"\t"+loc.Server+"\t"+loc.Path) {
				t.Fatalf("%q -> %+v is no whole line of the input", dir, loc)
			}
		}
	})
}

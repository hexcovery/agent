package hostroot

import "testing"

func TestPath(t *testing.T) {
	for _, c := range []struct {
		root  string
		elems []string
		want  string
	}{
		{"", []string{"proc"}, "/proc"},
		{"/host", []string{"proc"}, "/host/proc"},
		{"/host", []string{"proc", "1", "net"}, "/host/proc/1/net"},
		{"/host/", []string{"sys", "class", "net"}, "/host/sys/class/net"},
	} {
		if got := Path(c.root, c.elems...); got != c.want {
			t.Errorf("Path(%q, %v) = %q, want %q", c.root, c.elems, got, c.want)
		}
	}
}

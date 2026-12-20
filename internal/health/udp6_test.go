package health

import (
	"os/exec"
	"strings"
	"testing"
)

func TestDHCP6HAListener(t *testing.T) {
	base := ReadinessCommand("dhcp6")[2]
	script := strings.TrimPrefix(DHCP6HAReadiness()[2], base)
	for _, tc := range []struct {
		socket string
		ready  bool
	}{
		{"", false},
		{"0: 0000:0222 0000:0000 07", false},
		{"0: 0000:0223 0000:0000 07", true},
	} {
		cmd := exec.Command("sh", "-c", strings.ReplaceAll(script, "/proc/net/udp6", "/dev/stdin"))
		cmd.Stdin = strings.NewReader(tc.socket + "\n")
		if got := cmd.Run() == nil; got != tc.ready {
			t.Errorf("socket %q: got ready=%v", tc.socket, got)
		}
	}
}

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package kea

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

func TestHAListenerPort(t *testing.T) {
	p := func(v int32) *int32 { return &v }
	cases := []struct {
		name     string
		listener *int32
		cs       *keav1alpha1.ControlSocket
		port     int32
		explicit bool
	}{
		{"nothing set", nil, nil, 8000, false},
		{"UNIX socket without port", nil, &keav1alpha1.ControlSocket{SocketType: testSocketTypeUnix}, 8000, false},
		{"socket-port keeps choosing it (UNIX)", nil, &keav1alpha1.ControlSocket{SocketType: testSocketTypeUnix, SocketPort: p(8080)}, 8080, true},
		{"socket-port keeps choosing it (HTTP)", nil, &keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketPort: p(8000)}, 8000, true},
		{"http-listener-port wins", p(8100), &keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketPort: p(8001)}, 8100, true},
	}
	for _, tc := range cases {
		port, explicit := HAListenerPort(&keav1alpha1.HAConfig{HTTPListenerPort: tc.listener}, tc.cs)
		if port != tc.port || explicit != tc.explicit {
			t.Errorf("%s: HAListenerPort = %d, %v; want %d, %v", tc.name, port, explicit, tc.port, tc.explicit)
		}
	}
}

// collisionCase is one control socket next to the HA listener of server1,
// whose peer URL is http://<podIP>:8000/ unless url says otherwise. "{pod}"
// and "{nad}" in address stand for the pod's address and a second interface's.
type collisionCase struct {
	name, socketType, address string
	port                      *int32
	listener                  *int32
	url                       string
	conflict                  bool
}

func collisionCases() []collisionCase {
	p := func(v int32) *int32 { return &v }
	return []collisionCase{
		{name: "default address", socketType: testSocketTypeHTTP, port: p(8000)},
		{name: "127.0.0.1", socketType: testSocketTypeHTTP, address: testLoopbackIP, port: p(8000)},
		{name: "127.0.0.2", socketType: testSocketTypeHTTP, address: "127.0.0.2", port: p(8000)},
		{name: "::1", socketType: testSocketTypeHTTP, address: "::1", port: p(8000)},
		{name: "0.0.0.0", socketType: testSocketTypeHTTP, address: listenAnyIP4, port: p(8000), conflict: true},
		{name: ":: (dual stack)", socketType: testSocketTypeHTTP, address: "::", port: p(8000), conflict: true},
		{name: "pod address", socketType: testSocketTypeHTTP, address: "{pod}", port: p(8000), conflict: true},
		{name: "second interface (NAD) address", socketType: testSocketTypeHTTP, address: "{nad}", port: p(8000)},
		{name: "0.0.0.0 without socket-port (Kea: 8000)", socketType: testSocketTypeHTTP, address: listenAnyIP4, conflict: true},
		{name: "0.0.0.0 on another port", socketType: testSocketTypeHTTP, address: listenAnyIP4, port: p(8001), url: ":8000"},
		{name: "0.0.0.0, http-listener-port apart", socketType: testSocketTypeHTTP, address: listenAnyIP4, port: p(8001), listener: p(8100), url: ":8100"},
		{name: "UNIX socket", socketType: testSocketTypeUnix, port: p(8000)},
	}
}

// spec returns the control socket and HA configuration of a case, for a pod
// at podIP with a second interface at nadIP.
func (c collisionCase) spec(podIP, nadIP string) (*keav1alpha1.ControlSocket, *keav1alpha1.HAConfig) {
	addr := strings.NewReplacer("{pod}", podIP, "{nad}", nadIP).Replace(c.address)
	cs := &keav1alpha1.ControlSocket{SocketType: c.socketType, SocketAddress: addr, SocketPort: c.port}
	if c.socketType == testSocketTypeUnix {
		cs = &keav1alpha1.ControlSocket{SocketType: c.socketType, SocketName: testCtrlSocket4, SocketPort: c.port}
	}
	port := ":8000"
	if c.url != "" {
		port = c.url
	}
	ha := &keav1alpha1.HAConfig{ThisServerName: testServerName1, Mode: testHAModeLB, HTTPListenerPort: c.listener,
		Peers: []keav1alpha1.HAPeer{
			{Name: testServerName1, URL: "http://" + podIP + port + "/", Role: testRolePrimary},
			{Name: testServerName2, URL: "http://192.0.2.200" + port + "/", Role: testRoleSecondary},
		}}
	return cs, ha
}

func TestHAControlSocketCollisionRule(t *testing.T) {
	for _, c := range collisionCases() {
		cs, ha := c.spec("10.128.0.5", "192.168.50.5")
		err := checkHAListeners(ha, cs, testServerName1)
		if (err != nil) != c.conflict {
			t.Errorf("%s: checkHAListeners = %v, want conflict %v", c.name, err, c.conflict)
		}
		if err != nil && !strings.Contains(err.Error(), "http-listener-port") {
			t.Errorf("%s: error %q does not name the field to set", c.name, err)
		}
	}

	p := func(v int32) *int32 { return &v }
	extra := []struct {
		name     string
		cs       *keav1alpha1.ControlSocket
		ha       *keav1alpha1.HAConfig
		thisSrv  string
		conflict bool
	}{
		{"any TCP socket type is checked (https once the CRD allows it)",
			&keav1alpha1.ControlSocket{SocketType: "https", SocketAddress: listenAnyIP4, SocketPort: p(8000)},
			&keav1alpha1.HAConfig{Peers: []keav1alpha1.HAPeer{{Name: testServerName1}}}, testServerName1, true},
		{"0.0.0.0 and an IPv6 peer URL do not overlap",
			&keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: listenAnyIP4, SocketPort: p(8000)},
			&keav1alpha1.HAConfig{Peers: []keav1alpha1.HAPeer{{Name: testServerName1, URL: "http://[fd00::5]:8000/"}}}, testServerName1, false},
		{"only this server's listener counts",
			&keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: "10.128.0.6", SocketPort: p(8000)},
			&keav1alpha1.HAConfig{Peers: []keav1alpha1.HAPeer{
				{Name: testServerName1, URL: "http://10.128.0.5:8000/"}, {Name: testServerName2, URL: "http://10.128.0.6:8000/"}}},
			testServerName1, false},
		{"unknown this server: every peer is checked",
			&keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: "10.128.0.6", SocketPort: p(8000)},
			&keav1alpha1.HAConfig{Peers: []keav1alpha1.HAPeer{
				{Name: testServerName1, URL: "http://10.128.0.5:8000/"}, {Name: testServerName2, URL: "http://10.128.0.6:8000/"}}},
			"", true},
		{"http-listener-port must match explicit peer URLs",
			nil, &keav1alpha1.HAConfig{HTTPListenerPort: p(8100), Peers: []keav1alpha1.HAPeer{{Name: testServerName1, URL: "http://a:8000/"}}},
			testServerName1, true},
	}
	for _, tc := range extra {
		if err := checkHAListeners(tc.ha, tc.cs, tc.thisSrv); (err != nil) != tc.conflict {
			t.Errorf("%s: checkHAListeners = %v, want error %v", tc.name, err, tc.conflict)
		}
	}
}

// TestHAControlSocketCollisionMatchesKea starts kea-dhcp4 with every
// collisionCases control socket next to its HA listener and checks that Kea
// fails to start exactly when checkHAListeners reports a conflict. The
// configuration is the renderer's, with the control socket put in after
// rendering (the renderer would refuse the colliding ones). The pod has a
// second interface for the NAD case. It runs with KEA_CONFIG_CHECK=1.
func TestHAControlSocketCollisionMatchesKea(t *testing.T) {
	k := keaContainerCheck(t)
	image := k.image(t, resources.ComponentDhcp4)
	podman := func(args ...string) (string, error) {
		out, err := exec.Command(k.podman, args...).CombinedOutput()
		return string(out), err
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000)
	nets := map[string]string{"kea-coll-pod-" + suffix: "10.89.181", "kea-coll-nad-" + suffix: "10.89.182"}
	for name, prefix := range nets {
		if out, err := podman("network", "create", "--subnet", prefix+".0/24", name); err != nil {
			t.Fatalf("creating network: %v\n%s", err, out)
		}
		t.Cleanup(func() { _, _ = podman("network", "rm", "-f", name) })
	}

	for i, c := range collisionCases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			podIP, nadIP := fmt.Sprintf("10.89.181.%d", 10+i), fmt.Sprintf("10.89.182.%d", 10+i)
			cs, ha := c.spec(podIP, nadIP)
			want := checkHAListeners(ha, cs, testServerName1) != nil

			// Render with a UNIX socket of the same port (HAListenerPort
			// ignores the type), then put the case's socket in.
			unix := &keav1alpha1.ControlSocket{SocketType: testSocketTypeUnix, SocketName: testCtrlSocket4, SocketPort: cs.SocketPort}
			data, err := NewDhcp4ConfigRenderer(&keav1alpha1.KeaDhcp4ServerSpec{
				InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{"*"}, DHCPSocketType: testDHCPSocketUDP},
				ControlSocket:    unix,
				Subnet4:          []keav1alpha1.Subnet4{{ID: 1, Subnet: "10.89.181.0/24"}},
				HighAvailability: ha,
			}).RenderJSON()
			if err != nil {
				t.Fatalf("RenderJSON: %v", err)
			}
			var cfg map[string]map[string]interface{}
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			// The user's socket is the first of control-sockets.
			cfg["Dhcp4"]["control-sockets"].([]interface{})[0] = renderControlSocket(cs)
			if data, err = json.Marshal(cfg); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "kea-dhcp4.conf"), data, 0o644); err != nil {
				t.Fatal(err)
			}
			container := fmt.Sprintf("kea-coll-%s-%d", suffix, i)
			if out, err := podman("run", "-d", "--name", container,
				"--network", "kea-coll-pod-"+suffix+":ip="+podIP, "--network", "kea-coll-nad-"+suffix+":ip="+nadIP,
				"--cap-add=NET_RAW", "--cap-add=NET_BIND_SERVICE", "--cap-add=NET_ADMIN",
				"-v", dir+":/cfg:ro,z", "--entrypoint", "/usr/sbin/kea-dhcp4",
				image, "-c", "/cfg/kea-dhcp4.conf"); err != nil {
				t.Fatalf("starting kea-dhcp4: %v\n%s", err, out)
			}
			t.Cleanup(func() { _, _ = podman("rm", "-f", container) })

			var logs string
			started, failed := false, false
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !started && !failed; {
				time.Sleep(500 * time.Millisecond)
				logs, _ = podman("logs", container)
				started = strings.Contains(logs, "DHCP4_STARTED")
				failed = strings.Contains(logs, "DHCP4_INIT_FAIL") || strings.Contains(logs, "DHCP4_CONFIG_LOAD_FAIL")
			}
			if !started && !failed {
				t.Fatalf("kea-dhcp4 neither started nor failed in 20s:\n%s", logs)
			}
			if failed && !strings.Contains(logs, "Address in use") {
				t.Fatalf("kea-dhcp4 failed for another reason:\n%s", logs)
			}
			if failed != want {
				t.Errorf("control socket %+v: Kea collision = %v, checkHAListeners conflict = %v\n%s", *cs, failed, want, logs)
			}
		})
	}
}

// The rendered HA hook must not change for servers that existed before
// http-listener-port: an unchanged config hash means no rollout on upgrade.
func TestHAHookUnchangedWithoutListenerPort(t *testing.T) {
	port := int32(8080)
	spec := &keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{"*"}},
		ControlSocket:    &keav1alpha1.ControlSocket{SocketType: testSocketTypeUnix, SocketName: testCtrlSocket4, SocketPort: &port},
		HighAvailability: &keav1alpha1.HAConfig{ThisServerName: testServerName1, Peers: []keav1alpha1.HAPeer{
			{Name: testServerName1, URL: "http://a:8080/", Role: testRolePrimary},
			{Name: testServerName2, URL: "http://b:8080/", Role: testRoleSecondary},
		}},
	}
	haParams := func(spec *keav1alpha1.KeaDhcp4ServerSpec) map[string]interface{} {
		t.Helper()
		data, err := NewDhcp4ConfigRenderer(spec).RenderJSON()
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Dhcp4 struct {
				Hooks []struct {
					Parameters struct {
						HA []map[string]interface{} `json:"high-availability"`
					} `json:"parameters"`
				} `json:"hooks-libraries"`
			} `json:"Dhcp4"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			t.Fatal(err)
		}
		for _, h := range cfg.Dhcp4.Hooks {
			if len(h.Parameters.HA) == 1 {
				return h.Parameters.HA[0]
			}
		}
		t.Fatal("no HA hook rendered")
		return nil
	}
	got := haParams(spec)
	if got["http-listener-port"] != float64(8080) || got["http-dedicated-listener"] != true {
		t.Errorf("UNIX socket-port 8080: HA hook = %v, want the dedicated listener on 8080 as before", got)
	}
	spec.ControlSocket.SocketPort = nil
	if got := haParams(spec); got["http-listener-port"] != nil || got["http-dedicated-listener"] != nil {
		t.Errorf("no port set: HA hook = %v, want no listener keys (Kea uses the peer URL) as before", got)
	}
}

// TestHAPeersWithHTTPControlSocketsInKea runs two kea-dhcp4 HA peers with
// HTTP control sockets on a podman network and checks that both start, that
// they reach each other (load-balancing needs heartbeats both ways, after a
// lease sync), and that the control socket answers commands directly:
//   - v0.0.36's layout: the control socket on loopback (Kea's default) and
//     socket-port shared with the HA listener. Clients must be in the pod.
//   - the control socket on 0.0.0.0, the HA listener on http-listener-port.
//     A client in the other container reaches the control socket.
//
// It runs with KEA_CONFIG_CHECK=1 (see keaContainerCheck).
func TestHAPeersWithHTTPControlSocketsInKea(t *testing.T) {
	k := keaContainerCheck(t)
	image := k.image(t, resources.ComponentDhcp4)
	podman := func(args ...string) (string, error) {
		out, err := exec.Command(k.podman, args...).CombinedOutput()
		return string(out), err
	}
	p := func(v int32) *int32 { return &v }

	cases := []struct {
		name, net, address string
		csPort             int32
		listener           *int32
		fromPeer           bool // query server1's control socket from server2's container
	}{
		{"v0.0.36 loopback control socket sharing socket-port", "10.89.177", "", 8000, nil, false},
		{"control socket on 0.0.0.0, http-listener-port apart", "10.89.178", listenAnyIP4, 8001, p(8100), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			network := fmt.Sprintf("kea-ha-test-%d", time.Now().UnixNano()%1_000_000)
			subnet := tc.net + ".0/24"
			ips := map[string]string{testServerName1: tc.net + ".10", testServerName2: tc.net + ".11"}
			if out, err := podman("network", "create", "--subnet", subnet, network); err != nil {
				t.Fatalf("creating network: %v\n%s", err, out)
			}
			t.Cleanup(func() { _, _ = podman("network", "rm", "-f", network) })

			cs := &keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: tc.address, SocketPort: p(tc.csPort)}
			haPort, _ := HAListenerPort(&keav1alpha1.HAConfig{HTTPListenerPort: tc.listener}, cs)
			hb, mrd, sync := int32(1000), int32(3000), int32(5000)
			for _, name := range []string{testServerName1, testServerName2} {
				spec := &keav1alpha1.KeaDhcp4ServerSpec{
					InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{"*"}, DHCPSocketType: testDHCPSocketUDP},
					ControlSocket:    cs,
					Subnet4: []keav1alpha1.Subnet4{{ID: 1, Subnet: subnet,
						Pools: []keav1alpha1.Pool4{{Pool: tc.net + ".100 - " + tc.net + ".200"}}}},
					HighAvailability: &keav1alpha1.HAConfig{
						ThisServerName: name, Mode: testHAModeLB, HTTPListenerPort: tc.listener,
						HeartbeatDelay: &hb, MaxResponseDelay: &mrd, SyncTimeout: &sync,
						Peers: []keav1alpha1.HAPeer{
							{Name: testServerName1, URL: fmt.Sprintf("http://%s:%d/", ips[testServerName1], haPort), Role: testRolePrimary},
							{Name: testServerName2, URL: fmt.Sprintf("http://%s:%d/", ips[testServerName2], haPort), Role: testRoleSecondary},
						},
					},
				}
				data, err := NewDhcp4ConfigRenderer(spec).RenderJSON()
				if err != nil {
					t.Fatalf("RenderJSON: %v", err)
				}
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "kea-dhcp4.conf"), data, 0o644); err != nil {
					t.Fatal(err)
				}
				container := network + "-" + name
				if out, err := podman("run", "-d", "--name", container, "--network", network, "--ip", ips[name],
					"--cap-add=NET_RAW", "--cap-add=NET_BIND_SERVICE", "--cap-add=NET_ADMIN",
					"-v", dir+":/cfg:ro,z", "--entrypoint", "/usr/sbin/kea-dhcp4",
					image, "-c", "/cfg/kea-dhcp4.conf"); err != nil {
					t.Fatalf("starting %s: %v\n%s", name, err, out)
				}
				t.Cleanup(func() {
					if t.Failed() {
						logs, _ := podman("logs", container)
						t.Logf("--- %s logs ---\n%s", name, logs)
					}
					_, _ = podman("rm", "-f", container)
				})
			}

			// command sends a Kea command to a daemon's HTTP control socket
			// with busybox wget, from the given container, as an API client would.
			command := func(from, host, cmd string) (map[string]interface{}, error) {
				out, err := podman("exec", network+"-"+from, "wget", "-qO-", "--header", "Content-Type: application/json",
					"--post-data", fmt.Sprintf(`{"command": %q}`, cmd), fmt.Sprintf("http://%s:%d/", host, tc.csPort))
				if err != nil {
					return nil, fmt.Errorf("%v: %s", err, out)
				}
				var resp []map[string]interface{}
				if err := json.Unmarshal([]byte(out), &resp); err != nil || len(resp) != 1 {
					return nil, fmt.Errorf("unexpected response %q: %v", out, err)
				}
				return resp[0], nil
			}

			deadline := time.Now().Add(90 * time.Second)
			states := map[string]string{}
			for time.Now().Before(deadline) {
				for _, name := range []string{testServerName1, testServerName2} {
					resp, err := command(name, testLoopbackIP, "ha-heartbeat")
					if err != nil {
						states[name] = err.Error()
						continue
					}
					args, _ := resp["arguments"].(map[string]interface{})
					states[name], _ = args["state"].(string)
				}
				if states[testServerName1] == testHAModeLB && states[testServerName2] == testHAModeLB {
					break
				}
				time.Sleep(2 * time.Second)
			}
			if states[testServerName1] != testHAModeLB || states[testServerName2] != testHAModeLB {
				t.Fatalf("HA states after 90s: %v, want both load-balancing", states)
			}

			from, host := testServerName1, testLoopbackIP
			if tc.fromPeer {
				from, host = testServerName2, ips[testServerName1]
			}
			resp, err := command(from, host, "version-get")
			if err != nil || resp["result"] != float64(0) {
				t.Fatalf("version-get from %s to %s:%d: %v, %v", from, host, tc.csPort, resp, err)
			}
			t.Logf("HA peers in load-balancing; control socket %s:%d (queried from %s), HA listener :%d; %v",
				host, tc.csPort, from, haPort, resp["text"])
		})
	}
}

func TestHATLS(t *testing.T) {
	ha := &keav1alpha1.HAConfig{TLS: &keav1alpha1.TLSConfig{}, Peers: []keav1alpha1.HAPeer{
		{Name: testServerName1, URL: "https://a:8000/"},
	}}
	check := func(valid bool) {
		t.Helper()
		if err := checkHAListeners(ha, nil, testServerName1); (err == nil) != valid {
			t.Fatalf("expected valid=%t, got %v", valid, err)
		}
	}
	check(false)
	ha.TLS.SecretRef.Name = "peer-cert"
	check(true)
	params := renderHAHooks(ha, testServerName1, 8000)[1]["parameters"].(map[string]interface{})
	got := params["high-availability"].([]map[string]interface{})[0]
	for key, want := range map[string]interface{}{
		"trust-anchor":         resources.TLSMountPath + "/ca.crt",
		"cert-file":            resources.TLSMountPath + "/tls.crt",
		"key-file":             resources.TLSMountPath + "/tls.key",
		"require-client-certs": true,
	} {
		if got[key] != want {
			t.Errorf("%s: got %v, want %v", key, got[key], want)
		}
	}
	ha.TLS.CertRequired = new(bool)
	check(false)
	ha.TLS.CertRequired = nil
	ha.Peers[0].URL = "http://a:8000/"
	check(false)
}

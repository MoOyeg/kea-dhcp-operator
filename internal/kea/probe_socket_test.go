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
	"strings"
	"testing"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

func renderedSockets(t *testing.T, data []byte, root string) (list []map[string]interface{}, single map[string]interface{}) {
	t.Helper()
	var cfg map[string]map[string]json.RawMessage
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if raw, ok := cfg[root]["control-sockets"]; ok {
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
	}
	if raw, ok := cfg[root]["control-socket"]; ok {
		if err := json.Unmarshal(raw, &single); err != nil {
			t.Fatal(err)
		}
	}
	return list, single
}

// Every DHCPv4, DHCPv6 and DHCP-DDNS configuration gets the loopback probe
// socket after the user's own; OmitProbeSocket renders the earlier format.
func TestProbeSocketRendered(t *testing.T) {
	unix := &keav1alpha1.ControlSocket{SocketType: testSocketTypeUnix, SocketName: "kea-ctrl"}
	type renderer struct {
		root string
		port int32
		fn   func(cs *keav1alpha1.ControlSocket, omit bool) ([]byte, error)
	}
	for name, r := range map[string]renderer{
		resources.ComponentDhcp4: {"Dhcp4", health.PortDhcp4, func(cs *keav1alpha1.ControlSocket, omit bool) ([]byte, error) {
			return (&Dhcp4ConfigRenderer{Spec: &keav1alpha1.KeaDhcp4ServerSpec{ControlSocket: cs}, OmitProbeSocket: omit}).RenderJSON()
		}},
		resources.ComponentDhcp6: {"Dhcp6", health.PortDhcp6, func(cs *keav1alpha1.ControlSocket, omit bool) ([]byte, error) {
			return (&Dhcp6ConfigRenderer{Spec: &keav1alpha1.KeaDhcp6ServerSpec{ControlSocket: cs}, OmitProbeSocket: omit}).RenderJSON()
		}},
		resources.ComponentDdns: {"DhcpDdns", health.PortDdns, func(cs *keav1alpha1.ControlSocket, omit bool) ([]byte, error) {
			return (&DdnsConfigRenderer{Spec: &keav1alpha1.KeaDhcpDdnsSpec{ControlSocket: cs}, OmitProbeSocket: omit}).RenderJSON()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			probe := map[string]interface{}{keySocketType: testSocketTypeHTTP, "socket-address": testLoopbackIP, "socket-port": float64(r.port)}
			for _, cs := range []*keav1alpha1.ControlSocket{nil, unix} {
				data, err := r.fn(cs, false)
				if err != nil {
					t.Fatal(err)
				}
				list, single := renderedSockets(t, data, r.root)
				if single != nil {
					t.Errorf("control-socket rendered next to control-sockets")
				}
				want := 1
				if cs != nil {
					want = 2
					if list[0]["socket-name"] != unix.SocketName {
						t.Errorf("the user's socket is not first: %v", list)
					}
				}
				if len(list) != want || !mapsEqual(list[want-1], probe) {
					t.Errorf("control-sockets = %v, want %d sockets ending with %v", list, want, probe)
				}

				data, err = r.fn(cs, true)
				if err != nil {
					t.Fatal(err)
				}
				list, single = renderedSockets(t, data, r.root)
				if list != nil || (cs == nil) != (single == nil) {
					t.Errorf("OmitProbeSocket rendered control-sockets %v, control-socket %v", list, single)
				}
			}
		})
	}
}

func mapsEqual(a, b map[string]interface{}) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

// A user socket on the probe port is refused only where Kea would fail to
// bind it: loopback, a wildcard, or Kea's default address.
func TestProbeSocketCollision(t *testing.T) {
	port := health.PortDhcp4
	other := port + 1
	for _, tc := range []struct {
		cs      keav1alpha1.ControlSocket
		refused bool
	}{
		{keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketPort: &port}, true},
		{keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: testLoopbackIP, SocketPort: &port}, true},
		{keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: "0.0.0.0", SocketPort: &port}, true},
		{keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: "::", SocketPort: &port}, true},
		{keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: "192.0.2.5", SocketPort: &port}, false},
		{keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketPort: &other}, false},
		{keav1alpha1.ControlSocket{SocketType: testSocketTypeUnix, SocketName: "s", SocketPort: &port}, false},
	} {
		cs := tc.cs
		_, err := NewDhcp4ConfigRenderer(&keav1alpha1.KeaDhcp4ServerSpec{ControlSocket: &cs}).RenderJSON()
		if (err != nil) != tc.refused || (err != nil && !strings.Contains(err.Error(), "health probes")) {
			t.Errorf("%+v: err = %v, refused want %v", cs, err, tc.refused)
		}
	}
}

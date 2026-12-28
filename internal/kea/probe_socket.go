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
	"fmt"
	"net"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
)

const (
	authTypeBasic  = "basic"
	authTypeKey    = "type"
	keySocketType  = "socket-type"
	socketTypeHTTP = "http"
)

// renderControlSockets renders the control sockets of a DHCPv4, DHCPv6 or
// DHCP-DDNS configuration and stores them in cfg.
//
// The operator adds a loopback HTTP socket on probePort (see
// internal/health) for the pod probes and its own status-get. Kea 3.0 takes
// several sockets in the control-sockets list; the user's socket stays first,
// where the Stork agent, which reads this file, finds it.
//
// omitProbe renders what template revisions before 6 rendered, a single
// control-socket and no probe socket. The controllers use it only to
// recognize a running configuration that differs from the current one by
// nothing but the probe socket; it is never written.
func renderControlSockets(cfg map[string]interface{}, user *keav1alpha1.ControlSocket, probePort int32, omitProbe bool, image string) error {
	if omitProbe {
		if cs := renderControlSocket(user); cs != nil {
			cfg["control-socket"] = cs
		}
		return nil
	}
	if err := checkProbeSocket(user, probePort); err != nil {
		return err
	}
	var sockets []map[string]interface{}
	if cs := renderControlSocket(user); cs != nil {
		sockets = append(sockets, cs)
	}
	sockets = append(sockets, map[string]interface{}{
		keySocketType:    socketTypeHTTP,
		"socket-address": health.Address,
		"socket-port":    probePort,
	})
	if health.Kea32OrLater(image) {
		if user != nil && user.SocketType == "http" {
			return fmt.Errorf("the Kea 3.2 daemon requires authenticated control sockets; omit the additional HTTP socket or use UNIX")
		}
		sockets[len(sockets)-1]["authentication"] = map[string]interface{}{authTypeKey: authTypeBasic, "realm": "kea-probe", "clients": []map[string]string{{"password-file": health.AuthPath}}}
	}
	cfg["control-sockets"] = sockets
	return nil
}

// checkProbeSocket rejects a user control socket that would bind the probe
// socket's port on loopback: Kea would fail to start with "Address in use".
func checkProbeSocket(user *keav1alpha1.ControlSocket, probePort int32) error {
	if user == nil || user.SocketType == socketTypeUnix {
		return nil
	}
	port := DefaultHAListenerPort
	if user.SocketPort != nil {
		port = *user.SocketPort
	}
	if port != probePort || !bindsLoopback(user.SocketAddress) {
		return nil
	}
	return fmt.Errorf("the %s control-socket (socket-address %q) binds port %d on loopback, which the operator "+
		"reserves for the health probes of this daemon; choose another socket-port", user.SocketType, user.SocketAddress, port)
}

// bindsLoopback reports whether a socket on addr binds 127.0.0.1. An empty
// addr is Kea's default, 127.0.0.1.
func bindsLoopback(addr string) bool {
	if addr == "" {
		return true
	}
	ip := net.ParseIP(addr)
	return ip != nil && (ip.Equal(net.ParseIP(health.Address)) || ip.IsUnspecified())
}

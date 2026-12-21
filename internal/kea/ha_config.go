/*
Copyright 2024.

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
	"net/url"
	"strconv"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
)

// DefaultHAListenerPort is the HA listener's port when nothing sets it, and
// the port Kea uses for an HTTP control socket without socket-port.
const DefaultHAListenerPort int32 = 8000

const httpsScheme = "https"
const socketTypeUnix = "unix"

// HAListenerPort returns the HA listener's port: the port the operator puts
// in the peer URLs it fills in and in the HA Services. Kea binds the HA
// hook's listener to this server's peer URL (host and port); the
// http-listener-* keys the renderer adds are ignored by Kea 3.0.2 (checked by
// TestHAControlSocketCollisionMatchesKea's fixtures) and are kept only so
// that existing servers render the same configuration. The second result says
// whether those keys are rendered.
//
// high-availability.http-listener-port wins. Without it, control-socket's
// socket-port is used, as before that field existed, else 8000.
func HAListenerPort(ha *keav1alpha1.HAConfig, cs *keav1alpha1.ControlSocket) (int32, bool) {
	if ha != nil && ha.HTTPListenerPort != nil {
		return *ha.HTTPListenerPort, true
	}
	if cs != nil && cs.SocketPort != nil {
		return *cs.SocketPort, true
	}
	return DefaultHAListenerPort, false
}

// checkHAListeners validates the HA listener against the peer URLs and the
// control socket. thisServer is the peer whose listener this configuration
// starts ("" when unknown: every peer is checked).
//
// A TCP control socket (any type but unix) cannot share the port of the HA
// listener on an overlapping address. Kea binds the HA listener to this
// server's URL host, which the init container replaces with the pod IP, so
// the control socket collides when it listens on a wildcard address (0.0.0.0
// covers IPv4 hosts and DNS names, :: covers every host) or on that same
// host. Loopback and other interface addresses, such as a NAD address, do
// not collide. Kea 3.0.2 fails to start on a collision with
// "CmdHttpListener::run failed: unable to setup TCP acceptor ... Address in use".
func checkHAListeners(ha *keav1alpha1.HAConfig, cs *keav1alpha1.ControlSocket, thisServer string) error {
	if ha == nil {
		return nil
	}
	if ha.TLS != nil {
		if ha.TLS.SecretRef.Name == "" || (ha.TLS.CertRequired != nil && !*ha.TLS.CertRequired) {
			return fmt.Errorf("HA mutual TLS requires secretRef.name and client certificates")
		}
		for _, peer := range ha.Peers {
			u, err := url.Parse(peer.URL)
			if err != nil || u.Scheme != httpsScheme || u.Hostname() == "" {
				return fmt.Errorf("HA TLS requires an HTTPS URL for peer %q", peer.Name)
			}
		}
	}
	defaultPort, _ := HAListenerPort(ha, cs)
	for _, peer := range ha.Peers {
		host, port, err := peerEndpoint(peer.URL, defaultPort)
		if err != nil {
			return fmt.Errorf("high-availability peer %q: %w", peer.Name, err)
		}
		if ha.HTTPListenerPort != nil && peer.URL != "" && port != *ha.HTTPListenerPort {
			return fmt.Errorf("high-availability peer %q: URL port %d differs from http-listener-port %d; "+
				"Kea listens on the URL's port", peer.Name, port, *ha.HTTPListenerPort)
		}
		if thisServer != "" && peer.Name != thisServer {
			continue
		}
		if cs == nil || cs.SocketType == socketTypeUnix {
			continue
		}
		csPort := DefaultHAListenerPort
		if cs.SocketPort != nil {
			csPort = *cs.SocketPort
		}
		if csPort == port && addressOverlaps(cs.SocketAddress, host) {
			return fmt.Errorf("the %s control-socket (socket-address %q) and the HA listener of peer %q "+
				"both bind port %d; set high-availability.http-listener-port to a different port, "+
				"or keep the control socket on loopback", cs.SocketType, cs.SocketAddress, peer.Name, port)
		}
	}
	return nil
}

// peerEndpoint returns a peer URL's host and port. An empty URL is filled in
// by the operator with a DNS name and defaultPort.
func peerEndpoint(rawURL string, defaultPort int32) (string, int32, error) {
	if rawURL == "" {
		return "", defaultPort, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return "", 0, fmt.Errorf("invalid URL %q", rawURL)
	}
	if u.Port() == "" {
		if u.Scheme == httpsScheme {
			return u.Hostname(), 443, nil
		}
		return u.Hostname(), 80, nil
	}
	p, err := strconv.ParseInt(u.Port(), 10, 32)
	if err != nil {
		return "", 0, fmt.Errorf("invalid port in URL %q", rawURL)
	}
	return u.Hostname(), int32(p), nil
}

// addressOverlaps reports whether a control socket on addr would bind an
// address the HA listener on host (an IP, a DNS name, or "" for the name the
// operator fills in) also binds. An empty addr is Kea's default, 127.0.0.1.
func addressOverlaps(addr, host string) bool {
	if addr == "" {
		return false
	}
	ip := net.ParseIP(addr)
	if ip == nil || ip.IsLoopback() {
		return false
	}
	hostIP := net.ParseIP(host) // nil for a DNS name: the pod's IP, unknown here
	switch {
	case ip.Equal(net.IPv6unspecified):
		return true
	case ip.Equal(net.IPv4zero):
		return hostIP == nil || hostIP.To4() != nil
	default:
		return hostIP != nil && hostIP.Equal(ip)
	}
}

const (
	hookLibPath      = "/usr/lib/kea/hooks/"
	haHookLib        = hookLibPath + "libdhcp_ha.so"
	leaseCmdsHookLib = hookLibPath + "libdhcp_lease_cmds.so"
	mysqlHookLib     = hookLibPath + "libdhcp_mysql.so"
	pgsqlHookLib     = hookLibPath + "libdhcp_pgsql.so"
)

// renderHAHooks returns the hook library entries for HA: libdhcp_lease_cmds.so
// and libdhcp_ha.so with the HA configuration nested under parameters.
// If serverNameOverride is non-empty, it replaces the this-server-name from the spec.
// If haListenerPort > 0, a dedicated HTTP listener is configured for HA peer communication.
func renderHAHooks(ha *keav1alpha1.HAConfig, serverNameOverride string, haListenerPort int32) []map[string]interface{} {
	if ha == nil {
		return nil
	}

	serverName := ha.ThisServerName
	if serverNameOverride != "" {
		serverName = serverNameOverride
	}

	// Build the HA configuration map
	haConfig := map[string]interface{}{
		"this-server-name": serverName,
	}
	if ha.TLS != nil {
		haConfig["trust-anchor"] = "/etc/kea/tls/ca.crt"
		haConfig["cert-file"] = "/etc/kea/tls/tls.crt"
		haConfig["key-file"] = "/etc/kea/tls/tls.key"
		haConfig["require-client-certs"] = true
	}
	setIfNotEmpty(haConfig, "mode", ha.Mode)
	setIfNotNil(haConfig, "heartbeat-delay", ha.HeartbeatDelay)
	setIfNotNil(haConfig, "max-response-delay", ha.MaxResponseDelay)
	setIfNotNil(haConfig, "max-ack-delay", ha.MaxAckDelay)
	setIfNotNil(haConfig, "max-unacked-clients", ha.MaxUnackedClients)
	setIfNotNil(haConfig, "send-lease-updates", ha.SendLeaseUpdates)
	setIfNotNil(haConfig, "sync-leases", ha.SyncLeases)
	setIfNotNil(haConfig, "sync-timeout", ha.SyncTimeout)
	setIfNotNil(haConfig, "sync-page-limit", ha.SyncPageLimit)
	setIfNotNil(haConfig, "delayed-updates-limit", ha.DelayedUpdatesLimit)

	// Peers
	if len(ha.Peers) > 0 {
		peers := make([]map[string]interface{}, 0, len(ha.Peers))
		for _, p := range ha.Peers {
			pm := map[string]interface{}{
				fieldName: p.Name,
				"url":     p.URL,
				"role":    p.Role,
			}
			setIfNotNil(pm, "auto-failover", p.AutoFailover)
			peers = append(peers, pm)
		}
		haConfig["peers"] = peers
	}

	// Multi-threading
	if ha.MultiThreading != nil {
		mt := map[string]interface{}{}
		setIfNotNil(mt, "enable-multi-threading", ha.MultiThreading.EnableMultiThreading)
		setIfNotNil(mt, "http-client-threads", ha.MultiThreading.HTTPClientThreads)
		setIfNotNil(mt, "http-listener-threads", ha.MultiThreading.HTTPListenerThreads)
		if len(mt) > 0 {
			haConfig["multi-threading"] = mt
		}
	}

	// Not effective: Kea 3.0.2 ignores these three keys and binds the HA
	// listener to this server's peer URL (host and port), which is why
	// http-listener-port works through the peer URLs the operator fills in.
	// Checked by running kea-dhcp4 with the keys at one port and the URL at
	// another: only the URL's port answered. They stay because removing them
	// changes the rendered configuration, and so the config hash, of every
	// existing HA server with a port set, which would restart its pods
	// (see TestLegacyWorkloadsRenderUnchanged). Don't rely on them; change
	// the peer URLs instead.
	if haListenerPort > 0 {
		haConfig["http-dedicated-listener"] = true
		haConfig["http-listener-address"] = listenAnyIP4
		haConfig["http-listener-port"] = haListenerPort
	}

	// Return two hook entries: lease_cmds first, then HA
	return []map[string]interface{}{
		{
			fieldLibrary: leaseCmdsHookLib,
		},
		{
			fieldLibrary: haHookLib,
			"parameters": map[string]interface{}{
				"high-availability": []map[string]interface{}{haConfig},
			},
		},
	}
}

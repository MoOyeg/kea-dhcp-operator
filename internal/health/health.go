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

// Package health defines how the operator checks a Kea daemon: the loopback
// HTTP control socket the operator adds to every DHCPv4, DHCPv6 and
// DHCP-DDNS configuration, the commands the pod probes and the operator run
// against it, and how a status-get response is judged.
//
// The Kea 3.0.2 images have BusyBox wget, whose nc cannot reach a UNIX
// socket, and no curl, socat or Python; a Kea HTTP control socket only
// accepts POST, so an httpGet probe cannot be used. Everything here runs
// BusyBox wget against 127.0.0.1.
package health

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Address is the probe control socket's address. Only processes in the pod
// (and, with hostNetwork, on the node) can reach it.
const Address = "127.0.0.1"

// Probe control socket ports. They differ per daemon so that a DHCPv4, a
// DHCPv6 and a DHCP-DDNS server using hostNetwork can share a node.
const (
	PortDhcp4 int32 = 9204
	PortDhcp6 int32 = 9206
	PortDdns  int32 = 9253
)

// Component names, as in internal/resources (which imports this package).
const (
	componentDhcp4 = "dhcp4"
	componentDhcp6 = "dhcp6"
	componentDdns  = "ddns"
)

// Port returns the probe control socket port of a component, or 0 for a
// component without one (the deprecated Control Agent).
func Port(component string) int32 {
	switch component {
	case componentDhcp4:
		return PortDhcp4
	case componentDhcp6:
		return PortDhcp6
	case componentDdns:
		return PortDdns
	}
	return 0
}

// ChecksDHCPService reports whether a component's status-get carries DHCP
// service state (sockets, disabled service). DHCP-DDNS only reports its
// PID and uptime.
func ChecksDHCPService(component string) bool {
	return component == componentDhcp4 || component == componentDhcp6
}

const wget = "wget"

// statusGet is the request body. It has no arguments, so nothing in it comes
// from a CR.
const statusGet = `{"command":"status-get"}`

// RequestTimeoutSeconds bounds one status-get (wget -T) of the readiness
// probe and of the operator.
const RequestTimeoutSeconds = 4

// LivenessTimeoutSeconds bounds one status-get of the startup and liveness
// probes. It is longer because Kea answers control commands on its main
// thread, and that thread also runs the database reconnect attempts: while
// one waits on an unreachable database (connect-timeout, 5 s by default, or
// a DNS lookup of about 10 s) Kea answers nothing, then catches up. On
// cluster2, a blocked database made Kea deaf for 10 s out of every 13 s; a
// 4 s liveness probe failed there, and four in a row would have restarted a
// healthy process.
const LivenessTimeoutSeconds = 12

func url(port int32) string {
	return fmt.Sprintf("http://%s:%d/", Address, port)
}

// wgetArgs is the wget invocation shared by the probes and the operator.
func wgetArgs(port int32, output string, timeoutSeconds int) []string {
	return []string{wget, "-q", "-O", output, "-T", fmt.Sprint(timeoutSeconds),
		"--header", "Content-Type: application/json", "--post-data", statusGet, url(port)}
}

// StatusCommand is the fixed command the operator runs in a Kea container
// through the Kubernetes exec API: no shell, and nothing taken from a CR or
// a pod. It prints the status-get response.
func StatusCommand(port int32) []string {
	return wgetArgs(port, "-", RequestTimeoutSeconds)
}

// LivenessCommand is the startup and liveness probe: Kea answers status-get
// on its control socket within LivenessTimeoutSeconds. It says nothing about
// the lease database, the DHCP sockets or the HA peer, so none of those
// restarts the container.
func LivenessCommand(port int32) []string {
	return wgetArgs(port, "/dev/null", LivenessTimeoutSeconds)
}

// Readiness failure reasons, shared by the readiness probe's output and the
// operator's assessment of a status-get response.
const (
	ReasonNotResponding       = "KeaNotResponding"
	ReasonStatusGetFailed     = "StatusGetFailed"
	ReasonSocketsNotReady     = "DHCPSocketsNotReady"
	ReasonDatabaseUnavailable = "DatabaseUnavailable"
	ReasonServiceDisabled     = "ServiceDisabled"
)

// ReadinessCommand is the readiness probe. For DHCPv4 and DHCPv6 the daemon
// must answer status-get, have its DHCP sockets open, and not have its
// service disabled by a lost database connection or by a dhcp-disable
// command. Service disabled by HA (a standby, a server synchronizing with
// its partner) does not fail it: a healthy standby is ready, and readiness
// never waits for the peer. DHCP-DDNS only has to answer.
//
// The script matches Kea's own formatting of the response (checked against
// the shipped images by TestProbesAgainstKea) and uses only shell builtins
// besides wget. It prints the reason, which the kubelet records in the
// probe failure event.
func ReadinessCommand(component string) []string {
	port := Port(component)
	if !ChecksDHCPService(component) {
		return LivenessCommand(port)
	}
	q := func(s string) string { return "'" + s + "'" }
	script := strings.Join([]string{
		"s=$(" + strings.Join(quoteAll(wgetArgs(port, "-", RequestTimeoutSeconds)), " ") + " 2>&1) || " +
			"{ echo " + q(ReasonNotResponding+": no answer to status-get on "+url(port)+": ") + `"$s"; exit 1; }`,
		`case "$s" in *` + q(`"result": 0`) + `*) ;; *) echo ` + q(ReasonStatusGetFailed+": ") + `"$s"; exit 1;; esac`,
		`case "$s" in *` + q(`"status": "ready"`) + `*) ;; *) echo ` + q(ReasonSocketsNotReady+": the DHCP sockets are not open") + `; exit 1;; esac`,
		`case "$s" in *` + q(`"disabled-by-db-connection": [  ]`) + `*) ;; *) echo ` + q(ReasonDatabaseUnavailable+": DHCP service is disabled until the database connection is restored") + `; exit 1;; esac`,
		`case "$s" in *` + q(`"disabled-by-user": false`) + `*) ;; *) echo ` + q(ReasonServiceDisabled+": DHCP service was disabled by a dhcp-disable command") + `; exit 1;; esac`,
	}, "\n")
	return []string{"sh", "-c", script}
}

// DHCP6HAReadiness also checks the kernel socket table, independently of HA.
func DHCP6HAReadiness() []string {
	cmd := ReadinessCommand("dhcp6")
	cmd[2] += "\n" + `while read -r slot local remote state rest; do
  case "$local:$state" in *:0223:07) exit 0;; esac
done < /proc/net/udp6
echo 'SocketsNotReady: UDP6 port 547 not bound'
exit 1`
	return cmd
}

func quoteAll(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = "'" + a + "'"
	}
	return out
}

// Status is the part of a status-get response the operator uses.
type Status struct {
	Result int    `json:"result"`
	Text   string `json:"text"`
	Args   struct {
		DHCPState *struct {
			DisabledByDBConnection []json.RawMessage `json:"disabled-by-db-connection"`
			DisabledByUser         bool              `json:"disabled-by-user"`
		} `json:"dhcp-state"`
		Sockets *struct {
			Status string   `json:"status"`
			Errors []string `json:"errors"`
		} `json:"sockets"`
		HA []HAStatus `json:"high-availability"`
	} `json:"arguments"`
}

// HAStatus is one HA relationship as status-get reports it.
type HAStatus struct {
	Mode    string `json:"ha-mode"`
	Servers struct {
		Local struct {
			Name  string `json:"server-name"`
			Role  string `json:"role"`
			State string `json:"state"`
		} `json:"local"`
		Remote *struct {
			Name                     string `json:"server-name"`
			Role                     string `json:"role"`
			LastState                string `json:"last-state"`
			Age                      *int64 `json:"age"`
			InTouch                  bool   `json:"in-touch"`
			CommunicationInterrupted bool   `json:"communication-interrupted"`
			UnackedClients           int64  `json:"unacked-clients"`
		} `json:"remote"`
	} `json:"ha-servers"`
}

// maxResponse bounds the response the operator parses.
const maxResponse = 64 << 10

// Parse decodes a status-get response: a one-element JSON array, as Kea's
// HTTP control socket returns it.
func Parse(out []byte) (*Status, error) {
	if len(out) > maxResponse {
		return nil, fmt.Errorf("status-get response is %d bytes, more than %d", len(out), maxResponse)
	}
	var resp []Status
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("status-get response is not a JSON array of results: %w", err)
	}
	if len(resp) != 1 {
		return nil, fmt.Errorf("status-get returned %d results, want 1", len(resp))
	}
	return &resp[0], nil
}

// Assessment is the operator's reading of a status-get response.
type Assessment struct {
	Ready   bool
	Reason  string
	Message string
}

// Assess applies the readiness probe's rules to a parsed response.
func Assess(s *Status, checkDHCP bool) Assessment {
	if s.Result != 0 {
		return Assessment{Reason: ReasonStatusGetFailed, Message: fmt.Sprintf("status-get returned result %d: %s", s.Result, s.Text)}
	}
	if !checkDHCP {
		return Assessment{Ready: true}
	}
	if sk := s.Args.Sockets; sk == nil || sk.Status != "ready" {
		msg := "the DHCP sockets are not open"
		if sk != nil {
			msg = fmt.Sprintf("the DHCP sockets are %s", sk.Status)
			if len(sk.Errors) > 0 {
				msg += ": " + strings.Join(sk.Errors, "; ")
			}
		}
		return Assessment{Reason: ReasonSocketsNotReady, Message: msg}
	}
	if st := s.Args.DHCPState; st != nil {
		if len(st.DisabledByDBConnection) > 0 {
			return Assessment{Reason: ReasonDatabaseUnavailable,
				Message: "DHCP service is disabled until the database connection is restored"}
		}
		if st.DisabledByUser {
			return Assessment{Reason: ReasonServiceDisabled, Message: "DHCP service was disabled by a dhcp-disable command"}
		}
	}
	return Assessment{Ready: true}
}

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
	"slices"
	"strconv"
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
	ReasonHAJoining           = "HAJoining"
	ReasonHAStateUnknown      = "HAStateUnknown"
)

// haJoiningStates are the HA states of a server that has started and does
// not answer DHCP clients yet: it waits to learn its partner's state
// (waiting), fetches the partner's leases (syncing), or has them and waits
// for the partner to notice (ready). Kea leaves each of them by itself, also
// when the partner never answers: after max-response-delay it serves alone,
// in partner-down.
var haJoiningStates = []string{"waiting", "syncing", haStateReady}

// haStateReady is the HA state of a server that has its partner's leases
// and does not serve yet; socketsReady is what status-get reports for open
// DHCP sockets.
const (
	haStateReady = "ready"
	socketsReady = "ready"
)

// HAJoining reports whether state is an HA state of a server that has
// started and does not hold its partner's leases or serve clients yet.
func HAJoining(state string) bool {
	return slices.Contains(haJoiningStates, state)
}

// HAStatePartnerDown is the HA state of a server that serves all clients
// because it takes its partner for dead.
const HAStatePartnerDown = "partner-down"

func haJoiningMessage(state string) string {
	return "the server is joining its HA partner (HA state " + state + ") and does not serve clients yet"
}

const haStateUnknownMessage = "status-get does not report the local HA state"

// ReadinessCommand is the readiness probe. For DHCPv4 and DHCPv6 the daemon
// must answer status-get, have its DHCP sockets open, and not have its
// service disabled by a lost database connection or by a dhcp-disable
// command. DHCP-DDNS only has to answer.
//
// With ha set (a server with an HA relationship) the server must also have
// finished joining its partner: it is not ready in the states of
// haJoiningStates. A pod that has just started is in them until it has
// fetched its partner's leases, so a rolling update, which replaces the next
// pod once this one is ready, does not take away the only copy of the
// leases; when the synchronization keeps failing, the pod stays unready and
// the rollout stops there. Readiness still never depends on the partner
// being up: a standby is ready, a server whose partner is gone stays ready
// (it serves, in load-balancing, communication-recovery or partner-down),
// and one that starts alone becomes ready when Kea moves it to partner-down.
//
// The script matches Kea's own formatting of the response (checked against
// the shipped images by TestProbesAgainstKea and TestHAReadinessAgainstKea)
// and uses only shell builtins besides wget. It prints the reason, which the
// kubelet records in the probe failure event.
func ReadinessCommand(component string, ha bool) []string {
	port := Port(component)
	if !ChecksDHCPService(component) {
		return LivenessCommand(port)
	}
	q := func(s string) string { return "'" + s + "'" }
	lines := []string{
		"s=$(" + strings.Join(quoteAll(wgetArgs(port, "-", RequestTimeoutSeconds)), " ") + " 2>&1) || " +
			"{ echo " + q(ReasonNotResponding+": no answer to status-get on "+url(port)+": ") + `"$s"; exit 1; }`,
		`case "$s" in *` + q(`"result": 0`) + `*) ;; *) echo ` + q(ReasonStatusGetFailed+": ") + `"$s"; exit 1;; esac`,
		`case "$s" in *` + q(`"status": "ready"`) + `*) ;; *) echo ` + q(ReasonSocketsNotReady+": the DHCP sockets are not open") + `; exit 1;; esac`,
		`case "$s" in *` + q(`"disabled-by-db-connection": [  ]`) + `*) ;; *) echo ` + q(ReasonDatabaseUnavailable+": DHCP service is disabled until the database connection is restored") + `; exit 1;; esac`,
		`case "$s" in *` + q(`"disabled-by-user": false`) + `*) ;; *) echo ` + q(ReasonServiceDisabled+": DHCP service was disabled by a dhcp-disable command") + `; exit 1;; esac`,
	}
	if ha {
		// The local server's state is the only "state" key of the response
		// (the partner's is "last-state").
		lines = append(lines, `case "$s" in *`+q(`"state": "`)+`*) ;; *) echo `+q(ReasonHAStateUnknown+": "+haStateUnknownMessage)+`; exit 1;; esac`)
		for _, state := range haJoiningStates {
			lines = append(lines, `case "$s" in *`+q(`"state": "`+state+`"`)+`*) echo `+q(ReasonHAJoining+": "+haJoiningMessage(state))+`; exit 1;; esac`)
		}
	}
	return []string{"sh", "-c", strings.Join(lines, "\n")}
}

func quoteAll(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = "'" + a + "'"
	}
	return out
}

// leasePage is how many leases LeaseCountCommand asks Kea for at a time, and
// leasePages how many pages it reads at most. Kea builds each answer in
// memory on its main thread, so the page bounds what one request costs it,
// like sync-page-limit bounds the pages HA partners fetch from each other.
const (
	leasePage  = 2000
	leasePages = 500
)

// LeaseCountCommand prints how many DHCPv4 leases the server holds in its
// lease database: the leases themselves, counted through lease4-get-page of
// the lease commands hook, which every HA server loads. Kea's statistics do
// not serve: a server that fetched its partner's leases reports none of them
// in assigned-addresses (seen on Kea 3.0.2, where a peer holding 25 fetched
// leases reported 0).
//
// The leases never leave the pod; the script prints the number, or says on
// standard error why it could not count and exits 1. A page is continued from the
// last address in it, read as the last IPv4 "ip-address" of the answer: a
// lease whose user context has an "ip-address" of its own would mislead
// that, so the script stops with an error when the next page would not
// start further on.
func LeaseCountCommand() []string {
	q := func(s string) string { return "'" + s + "'" }
	request := `{"command":"lease4-get-page","arguments":{"from":"'"$from"'","limit":` + fmt.Sprint(leasePage) + `}}`
	lines := []string{
		"from=start; n=0; i=0",
		"while [ $i -lt " + fmt.Sprint(leasePages) + " ]; do",
		"i=$((i+1))",
		"r=$(" + wget + " -q -O - -T " + fmt.Sprint(RequestTimeoutSeconds) + " --header " + q("Content-Type: application/json") +
			" --post-data " + q(request) + " " + url(PortDhcp4) + ") || { echo " + q("no answer to lease4-get-page") + " >&2; exit 1; }",
		`case "$r" in *` + q(`"result": 0`) + `*|*` + q(`"result": 3`) + `*) ;; *) echo "lease4-get-page failed: $r" | head -c 200 >&2; exit 1;; esac`,
		`c=${r#*` + q(`"count": `) + `}; c=${c%%[!0-9]*}; [ -n "$c" ] || c=0`,
		"n=$((n+c))",
		`[ "$c" -lt ` + fmt.Sprint(leasePage) + ` ] && { echo "$n"; exit 0; }`,
		`next=$(echo "$r" | grep -oE ` + q(`"ip-address": "[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+"`) + ` | tail -n 1); next=${next#*: \"}; next=${next%\"}`,
		`[ -n "$next" ] && [ "$next" != "$from" ] || { echo "cannot read the page of leases after $from" >&2; exit 1; }`,
		"from=$next",
		"done",
		"echo " + q("more than "+fmt.Sprint(leasePage*leasePages)+" leases") + " >&2; exit 1",
	}
	return []string{"sh", "-c", strings.Join(lines, "\n")}
}

// ParseLeaseCount reads the number LeaseCountCommand printed.
func ParseLeaseCount(out []byte) (int, error) {
	s := strings.TrimSpace(string(out))
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		if len(s) > 200 {
			s = s[:200]
		}
		return 0, fmt.Errorf("lease count: %q", s)
	}
	return n, nil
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

// Assess applies the readiness probe's rules to a parsed response; ha as for
// ReadinessCommand.
func Assess(s *Status, checkDHCP, ha bool) Assessment {
	if s.Result != 0 {
		return Assessment{Reason: ReasonStatusGetFailed, Message: fmt.Sprintf("status-get returned result %d: %s", s.Result, s.Text)}
	}
	if !checkDHCP {
		return Assessment{Ready: true}
	}
	if sk := s.Args.Sockets; sk == nil || sk.Status != socketsReady {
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
	if ha {
		if len(s.Args.HA) == 0 {
			return Assessment{Reason: ReasonHAStateUnknown, Message: haStateUnknownMessage}
		}
		for _, rel := range s.Args.HA {
			state := rel.Servers.Local.State
			if state == "" {
				return Assessment{Reason: ReasonHAStateUnknown, Message: haStateUnknownMessage}
			}
			if HAJoining(state) {
				return Assessment{Reason: ReasonHAJoining, Message: haJoiningMessage(state)}
			}
		}
	}
	return Assessment{Ready: true}
}

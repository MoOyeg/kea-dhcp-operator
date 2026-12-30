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

package health

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func response(dhcpState, sockets string) string {
	return `[ { "arguments": { "dhcp-state": { ` + dhcpState + ` }, "pid": 1, "sockets": ` + sockets + ` }, "result": 0 } ]`
}

const (
	enabled = `"disabled-by-db-connection": [  ], "disabled-by-local-command": [  ], "disabled-by-remote-command": [  ], "disabled-by-user": false, "globally-disabled": false`
	ready   = `{ "status": "ready" }`
)

// haResponse is a status-get response of a DHCPv4 server in an HA pair, in
// Kea 3.0.2's formatting, with the given local and partner state. HA
// disables the DHCP service of a server that does not serve, which is what
// the dhcp-state shows for the joining states.
func haResponse(local, partner string) string {
	state := enabled
	if slices.Contains(haJoiningStates, local) {
		state = disabledByHA
	}
	return `[ { "arguments": { "dhcp-state": { ` + state + ` }, "high-availability": [ { "ha-mode": "load-balancing", "ha-servers": { ` +
		`"local": { "role": "primary", "scopes": [ "server1" ], "server-name": "server1", "state": "` + local + `", "system-time": "2026-12-29 02:03:54" }, ` +
		`"remote": { "age": 4, "analyzed-packets": 0, "clock-skew": 0, "communication-interrupted": false, "connecting-clients": 0, "in-touch": true, ` +
		`"last-scopes": [ "server2" ], "last-state": "` + partner + `", "role": "secondary", "server-name": "server2", "system-time": "2026-12-29 02:03:54", ` +
		`"unacked-clients": 0, "unacked-clients-left": 0 } } } ], "multi-threading-enabled": true, "pid": 1, "sockets": ` + ready + `, "uptime": 5361 }, "result": 0 } ]`
}

const disabledByHA = `"disabled-by-db-connection": [  ], "disabled-by-local-command": [ 2000 ], "disabled-by-remote-command": [ 2001 ], "disabled-by-user": false, "globally-disabled": true`

type assessCase struct {
	name, resp string
	dhcp, ha   bool
	reason     string // "" for ready
	inMsg      string
}

func assessCases() []assessCase {
	cases := []assessCase{
		{"healthy", response(enabled, ready), true, false, "", ""},
		// Without an HA relationship of its own to check, service disabled
		// by HA commands does not make a server unready.
		{"disabled by HA", response(disabledByHA, ready), true, false, "", ""},
		{"database lost", response(`"disabled-by-db-connection": [ 1 ], "disabled-by-user": false, "globally-disabled": true`, ready), true, false, ReasonDatabaseUnavailable, "database"},
		{"dhcp-disable", response(`"disabled-by-db-connection": [  ], "disabled-by-user": true, "globally-disabled": true`, ready), true, false, ReasonServiceDisabled, "dhcp-disable"},
		{"sockets retrying", response(enabled, `{ "errors": [ "binding eth1: No such device" ], "status": "retrying" }`), true, false, ReasonSocketsNotReady, "retrying: binding eth1"},
		{"no sockets", `[ { "arguments": { "pid": 1 }, "result": 0 } ]`, true, false, ReasonSocketsNotReady, "not open"},
		{"command failed", `[ { "result": 1, "text": "boom" } ]`, true, false, ReasonStatusGetFailed, "boom"},
		{"DHCP-DDNS answers", `[ { "arguments": { "pid": 1, "uptime": 3 }, "result": 0 } ]`, false, false, "", ""},

		// An HA server is ready once it serves or stands by, whatever its
		// partner does, and not while it is still joining.
		{"HA load-balancing", haResponse("load-balancing", "load-balancing"), true, true, "", ""},
		{"HA hot-standby", haResponse("hot-standby", "hot-standby"), true, true, "", ""},
		{"HA partner-down", haResponse("partner-down", "unavailable"), true, true, "", ""},
		{"HA communication-recovery", haResponse("communication-recovery", "unavailable"), true, true, "", ""},
		{"HA passive-backup", haResponse("passive-backup", "unavailable"), true, true, "", ""},
		{"HA backup", haResponse("backup", "load-balancing"), true, true, "", ""},
		{"HA terminated", haResponse("terminated", "terminated"), true, true, "", ""},
		// The partner being in one of these states says nothing about us.
		{"HA partner joining", haResponse("partner-down", "syncing"), true, true, "", ""},
		{"HA partner ready", haResponse("load-balancing", "ready"), true, true, "", ""},
		{"HA waiting", haResponse("waiting", "load-balancing"), true, true, ReasonHAJoining, "HA state waiting"},
		{"HA syncing", haResponse("syncing", "partner-down"), true, true, ReasonHAJoining, "HA state syncing"},
		{"HA ready", haResponse("ready", "partner-down"), true, true, ReasonHAJoining, "HA state ready"},
		{"HA expected, none reported", response(enabled, ready), true, true, ReasonHAStateUnknown, "does not report"},
		// The same joining response read for a server without the HA rule.
		{"HA waiting, rule off", haResponse("waiting", "load-balancing"), true, false, "", ""},
		{"HA database lost first", strings.Replace(haResponse("syncing", "partner-down"), `"disabled-by-db-connection": [  ]`, `"disabled-by-db-connection": [ 1 ]`, 1), true, true, ReasonDatabaseUnavailable, "database"},
	}
	return cases
}

func TestAssess(t *testing.T) {
	for _, tc := range assessCases() {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Parse([]byte(tc.resp))
			if err != nil {
				t.Fatal(err)
			}
			a := Assess(s, tc.dhcp, tc.ha)
			if a.Ready != (tc.reason == "") || a.Reason != tc.reason || !strings.Contains(a.Message, tc.inMsg) {
				t.Errorf("Assess = %+v, want reason %q with %q", a, tc.reason, tc.inMsg)
			}
		})
	}
}

// The readiness probe is a shell script that matches the response as text,
// and the operator parses the same response as JSON. Both must reach the
// same verdict and name the same reason for every response. wget is replaced
// by a script that prints the response; the probe itself runs unchanged.
func TestReadinessScriptAgreesWithAssess(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh to run the probe script with")
	}
	for _, tc := range assessCases() {
		if !tc.dhcp {
			continue // DHCP-DDNS is probed with the liveness command
		}
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "response"), []byte(tc.resp), 0o600); err != nil {
				t.Fatal(err)
			}
			fake := "#!/bin/sh\ncat '" + filepath.Join(dir, "response") + "'\n"
			if err := os.WriteFile(filepath.Join(dir, wget), []byte(fake), 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := ReadinessCommand("dhcp4", tc.ha)
			if cmd[0] != "sh" || cmd[1] != "-c" || len(cmd) != 3 {
				t.Fatalf("readiness command is not a shell script: %q", cmd)
			}
			probe := exec.Command(sh, "-c", cmd[2])
			probe.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
			out, err := probe.CombinedOutput()
			if tc.reason == "" {
				if err != nil {
					t.Errorf("the probe fails a response the operator reads as ready: %v: %s", err, out)
				}
				return
			}
			if err == nil || !strings.HasPrefix(string(out), tc.reason+":") {
				t.Errorf("probe: err %v, output %q; the operator reads %s", err, out, tc.reason)
			}
			if tc.ha && tc.reason == ReasonHAJoining && !strings.Contains(string(out), tc.inMsg) {
				t.Errorf("probe output %q does not name the state (%q)", out, tc.inMsg)
			}
		})
	}
}

func TestParseRejects(t *testing.T) {
	for name, in := range map[string]string{
		"not JSON":    "wget: server returned error: HTTP/1.1 403 Forbidden",
		"empty":       "",
		"no results":  "[]",
		"two results": `[ { "result": 0 }, { "result": 0 } ]`,
		"object":      `{ "result": 0 }`,
		"oversized":   "[" + strings.Repeat(" ", maxResponse) + "]",
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: Parse accepted %.40q", name, in)
		}
	}
}

// The operator's command is fixed: wget straight, no shell, loopback only.
func TestCommandsAreFixed(t *testing.T) {
	for _, c := range []string{"dhcp4", "dhcp6", "ddns"} {
		port := Port(c)
		if port == 0 {
			t.Fatalf("%s has no probe port", c)
		}
		cmd := StatusCommand(port)
		if cmd[0] != wget || !strings.HasPrefix(cmd[len(cmd)-1], "http://127.0.0.1:") {
			t.Errorf("%s: status command %q", c, cmd)
		}
		live := LivenessCommand(port)
		if live[0] != wget {
			t.Errorf("%s: liveness command %q", c, live)
		}
		// Liveness waits longer than readiness for an answer: Kea is deaf
		// while a database reconnect attempt blocks its main thread.
		if !reflect.DeepEqual(arg(live, "-T"), fmt.Sprint(LivenessTimeoutSeconds)) || arg(cmd, "-T") != fmt.Sprint(RequestTimeoutSeconds) {
			t.Errorf("%s: timeouts: liveness %q, status %q", c, live, cmd)
		}
	}
	if Port("ctrl-agent") != 0 {
		t.Error("the Control Agent got a probe port")
	}
	if PortDhcp4 == PortDhcp6 || PortDhcp4 == PortDdns || PortDhcp6 == PortDdns {
		t.Error("probe ports must differ so daemons on the host network can share a node")
	}
}

func arg(cmd []string, flag string) string {
	for i, a := range cmd {
		if a == flag && i+1 < len(cmd) {
			return cmd[i+1]
		}
	}
	return ""
}

// Liveness must tolerate a Kea that is deaf for one blocked database
// reconnect attempt (10 s seen on cluster2), and still fit in its period.
func TestLivenessTimeoutCoversABlockedReconnect(t *testing.T) {
	if LivenessTimeoutSeconds <= 10 || LivenessTimeoutSeconds <= RequestTimeoutSeconds {
		t.Errorf("LivenessTimeoutSeconds = %d", LivenessTimeoutSeconds)
	}
}

// firstPage is what the script asks for first, and lastOfPage the last
// address of a full first page, which it asks to continue from.
const (
	firstPage  = "start"
	lastOfPage = "10.0.7.208"
)

// leasePageResponse is a lease4-get-page answer in Kea's formatting that
// claims count leases and lists the given addresses.
func leasePageResponse(result, count int, addresses ...string) string {
	leases := make([]string, 0, len(addresses))
	for _, a := range addresses {
		leases = append(leases, `{ "cltt": 1, "hw-address": "02:00:00:00:00:01", "ip-address": "`+a+`", "state": 0, "subnet-id": 1, "valid-lft": 3600 }`)
	}
	return fmt.Sprintf(`[ { "arguments": { "count": %d, "leases": [ %s ] }, "result": %d, "text": "%d IPv4 lease(s) found." } ]`,
		count, strings.Join(leases, ", "), result, count)
}

// TestLeaseCountScript runs the lease count script against a wget that
// serves prepared pages, keyed by the address the script asks to continue
// from.
func TestLeaseCountScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh to run the script with")
	}
	cases := []struct {
		name  string
		pages map[string]string
		want  int
		fails string
	}{
		{name: "no leases", pages: map[string]string{firstPage: leasePageResponse(3, 0)}, want: 0},
		{name: "one page", pages: map[string]string{firstPage: leasePageResponse(0, 25, "10.0.0.1", "10.0.0.25")}, want: 25},
		{name: "exactly one full page", pages: map[string]string{
			firstPage:  leasePageResponse(0, leasePage, "10.0.0.1", lastOfPage),
			lastOfPage: leasePageResponse(3, 0),
		}, want: leasePage},
		{name: "three pages", pages: map[string]string{
			firstPage:     leasePageResponse(0, leasePage, "10.0.0.1", lastOfPage),
			lastOfPage:    leasePageResponse(0, leasePage, "10.0.7.209", "10.0.15.160"),
			"10.0.15.160": leasePageResponse(0, 137, "10.0.15.161", "10.0.16.41"),
		}, want: 2*leasePage + 137},
		{name: "command refused", pages: map[string]string{
			firstPage: `[ { "result": 2, "text": "'lease4-get-page' command not supported." } ]`,
		}, fails: "lease4-get-page failed"},
		{name: "no answer", pages: map[string]string{}, fails: "no answer to lease4-get-page"},
		{name: "second page does not answer", pages: map[string]string{
			firstPage: leasePageResponse(0, leasePage, "10.0.0.1", lastOfPage),
		}, fails: "no answer to lease4-get-page"},
		{name: "page that does not move on", pages: map[string]string{
			firstPage:  leasePageResponse(0, leasePage, "10.0.0.1", lastOfPage),
			lastOfPage: leasePageResponse(0, leasePage, "10.0.0.1", lastOfPage),
		}, fails: "cannot read the page of leases after 10.0.7.208"},
		{name: "full page without an address", pages: map[string]string{
			firstPage: leasePageResponse(0, leasePage),
		}, fails: "cannot read the page of leases after start"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for from, body := range tc.pages {
				if err := os.WriteFile(filepath.Join(dir, "page-"+from), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// The request names where to continue: "from":"<address>".
			fake := "#!/bin/sh\nfor a; do case \"$a\" in *'\"from\":\"'*) f=${a#*'\"from\":\"'}; f=${f%%'\"'*};; esac; done\n" +
				"cat '" + dir + "'/page-\"$f\"\n"
			if err := os.WriteFile(filepath.Join(dir, wget), []byte(fake), 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := LeaseCountCommand()
			run := exec.Command(sh, "-c", cmd[2])
			run.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
			var stderr strings.Builder
			run.Stderr = &stderr
			out, err := run.Output()
			if tc.fails != "" {
				if err == nil || !strings.Contains(stderr.String(), tc.fails) {
					t.Fatalf("err %v, output %q, stderr %q; want a failure saying %q", err, out, stderr.String(), tc.fails)
				}
				if _, perr := ParseLeaseCount(out); perr == nil {
					t.Errorf("a failed count printed a number: %q", out)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v: %s", err, stderr.String())
			}
			if got, err := ParseLeaseCount(out); err != nil || got != tc.want {
				t.Errorf("counted %d (%v), want %d", got, err, tc.want)
			}
		})
	}
}

func TestParseLeaseCountRejects(t *testing.T) {
	for _, in := range []string{"", "abc", "-1", "12 leases", "1\n2"} {
		if n, err := ParseLeaseCount([]byte(in)); err == nil {
			t.Errorf("ParseLeaseCount(%q) = %d, want an error", in, n)
		}
	}
	if n, err := ParseLeaseCount([]byte(" 42\n")); err != nil || n != 42 {
		t.Errorf("ParseLeaseCount = %d, %v", n, err)
	}
}

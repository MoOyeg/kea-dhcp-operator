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
	"reflect"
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

func TestAssess(t *testing.T) {
	cases := []struct {
		name, resp string
		dhcp       bool
		reason     string // "" for ready
		inMsg      string
	}{
		{"healthy", response(enabled, ready), true, "", ""},
		// HA disables service on a server that is synchronizing or waiting,
		// and a hot standby serves no scope: both are ready.
		{"disabled by HA", response(`"disabled-by-db-connection": [  ], "disabled-by-local-command": [ 2000 ], "disabled-by-remote-command": [ 2001 ], "disabled-by-user": false, "globally-disabled": true`, ready), true, "", ""},
		{"database lost", response(`"disabled-by-db-connection": [ 1 ], "disabled-by-user": false, "globally-disabled": true`, ready), true, ReasonDatabaseUnavailable, "database"},
		{"dhcp-disable", response(`"disabled-by-db-connection": [  ], "disabled-by-user": true, "globally-disabled": true`, ready), true, ReasonServiceDisabled, "dhcp-disable"},
		{"sockets retrying", response(enabled, `{ "errors": [ "binding eth1: No such device" ], "status": "retrying" }`), true, ReasonSocketsNotReady, "retrying: binding eth1"},
		{"no sockets", `[ { "arguments": { "pid": 1 }, "result": 0 } ]`, true, ReasonSocketsNotReady, "not open"},
		{"command failed", `[ { "result": 1, "text": "boom" } ]`, true, ReasonStatusGetFailed, "boom"},
		{"DHCP-DDNS answers", `[ { "arguments": { "pid": 1, "uptime": 3 }, "result": 0 } ]`, false, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Parse([]byte(tc.resp))
			if err != nil {
				t.Fatal(err)
			}
			a := Assess(s, tc.dhcp)
			if a.Ready != (tc.reason == "") || a.Reason != tc.reason || !strings.Contains(a.Message, tc.inMsg) {
				t.Errorf("Assess = %+v, want reason %q with %q", a, tc.reason, tc.inMsg)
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

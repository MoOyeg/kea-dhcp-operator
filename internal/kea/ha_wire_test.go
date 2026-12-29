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
	"strings"
	"testing"
)

// wireConfig is a DHCPv4 configuration with one HA relationship; relationship
// and the two peers take extra members.
func wireConfig(relationship, peer1, peer2 string) string {
	return fmt.Sprintf(`{"Dhcp4": {"hooks-libraries": [
  {"library": "/usr/lib/kea/hooks/libdhcp_lease_cmds.so"},
  {"library": "/usr/lib/kea/hooks/libdhcp_ha.so", "parameters": {"high-availability": [{
    "this-server-name": "server1", "mode": "load-balancing"%s,
    "peers": [
      {"name": "server1", "role": "primary", "url": "http://a-0.a-hl.ns.svc.cluster.local:8000/"%s},
      {"name": "server2", "role": "secondary", "url": "http://a-1.a-hl.ns.svc.cluster.local:8000/"%s}
    ]}]}}]}}`, relationship, peer1, peer2)
}

func wireSettings(t *testing.T, config string) string {
	t.Helper()
	got, err := HAWireSettings([]byte(config))
	if err != nil {
		t.Fatalf("HAWireSettings: %v\n%s", err, config)
	}
	return got
}

// What v0.0.40 rendered for a resource and what this operator renders for
// it describe servers that can talk to each other, in every pod of the pair,
// and so do the configurations as the pods run them, with addresses in
// place of the names.
func TestHAWireSettingsOfAnEarlierRelease(t *testing.T) {
	var all []string
	for _, w := range []*goldenWorkload{
		loadGoldenWorkload(t, legacyGolden, "v0.0.40"),
		loadGoldenWorkload(t, currentGolden, "current"),
	} {
		for name, conf := range w.configs {
			all = append(all, wireSettings(t, conf))
			started := strings.NewReplacer(
				"ha-test-dhcp4-0.ha-test-dhcp4-hl.default.svc.cluster.local", "10.128.2.14",
				"ha-test-dhcp4-1.ha-test-dhcp4-hl.default.svc.cluster.local", "10.131.0.9").Replace(conf)
			if started == conf {
				t.Fatalf("%s ConfigMap %s has none of the peer names the pods replace", w.label, name)
			}
			all = append(all, wireSettings(t, started))
		}
	}
	if len(all) != 8 {
		t.Fatalf("%d configurations, want two pods of two releases, as rendered and as started", len(all))
	}
	for i, got := range all {
		if got != all[0] {
			t.Errorf("configuration %d has settings %s and configuration 0 has %s", i, got, all[0])
		}
	}
}

func TestHAWireSettings(t *testing.T) {
	base := wireConfig("", "", "")
	want := wireSettings(t, base)

	same := map[string]string{
		"another this-server-name":     strings.Replace(base, `"this-server-name": "server1"`, `"this-server-name": "server2"`, 1),
		"addresses for names":          strings.NewReplacer("a-0.a-hl.ns.svc.cluster.local", "10.0.0.1", "a-1.a-hl.ns.svc.cluster.local", "[fd00::2]").Replace(base),
		"peers in another order":       strings.Replace(wireConfig("", "", ""), `"peers": [`, `"peers": [{"name": "server2", "role": "secondary", "url": "http://x:8000/"}, {"name": "server1", "role": "primary", "url": "http://y:8000/"}], "ignored": [`, 1),
		"timers":                       wireConfig(`, "heartbeat-delay": 1000, "max-response-delay": 5000`, "", ""),
		"other settings of the server": strings.Replace(base, `{"Dhcp4": {`, `{"Dhcp4": {"valid-lifetime": 600, "control-sockets": [{"socket-type": "http", "socket-port": 9204}],`, 1),
	}
	for name, config := range same {
		if got := wireSettings(t, config); got != want {
			t.Errorf("%s: settings %s, want those of the base configuration, %s", name, got, want)
		}
	}
	// A setting on the relationship is every peer's that has not its own.
	onRelationship := wireSettings(t, wireConfig(`, "trust-anchor": "/tls/ca.crt"`, "", ""))
	onPeers := wireSettings(t, wireConfig("", `, "trust-anchor": "/tls/ca.crt"`, `, "trust-anchor": "/tls/ca.crt"`))
	if onRelationship != onPeers {
		t.Errorf("a trust anchor on the relationship gives %s and the same on both peers %s", onRelationship, onPeers)
	}

	different := map[string]string{
		"mode":                     strings.Replace(base, `"load-balancing"`, `"hot-standby"`, 1),
		"listener port":            strings.ReplaceAll(base, ":8000/", ":8001/"),
		"one peer's port":          strings.Replace(base, "a-1.a-hl.ns.svc.cluster.local:8000/", "a-1.a-hl.ns.svc.cluster.local:8001/", 1),
		"scheme":                   strings.ReplaceAll(base, "http://", "https://"),
		"default port of a scheme": strings.ReplaceAll(base, ":8000/", "/"),
		"peer name":                strings.Replace(base, `"name": "server2"`, `"name": "server3"`, 1),
		"role":                     strings.Replace(base, `"role": "secondary"`, `"role": "standby"`, 1),
		"a third peer":             strings.Replace(base, `"peers": [`, `"peers": [{"name": "server3", "role": "backup", "url": "http://b:8000/"},`, 1),
		"trust anchor":             wireConfig(`, "trust-anchor": "/tls/ca.crt"`, "", ""),
		"client certificates":      wireConfig(`, "trust-anchor": "/tls/ca.crt", "cert-file": "/tls/tls.crt", "key-file": "/tls/tls.key"`, "", ""),
		"require-client-certs":     wireConfig(`, "require-client-certs": false`, "", ""),
		"basic authentication":     wireConfig("", `, "basic-auth-user": "kea", "basic-auth-password-file": "/auth/password"`, ""),
		"one peer's trust anchor":  wireConfig(`, "trust-anchor": "/tls/ca.crt"`, "", `, "trust-anchor": "/tls/other.crt"`),
	}
	seen := map[string]string{want: "the base configuration"}
	for name, config := range different {
		got := wireSettings(t, config)
		if other, ok := seen[got]; ok {
			t.Errorf("a change of %s gives the settings of %s", name, other)
		}
		seen[got] = "a change of " + name
	}
}

// A configuration whose HA settings cannot be read has no settings: the
// operator then knows nothing about the pod, which is not agreement.
func TestHAWireSettingsUnreadable(t *testing.T) {
	base := wireConfig("", "", "")
	for name, config := range map[string]string{
		"empty":                 "",
		"not JSON":              "Dhcp4 {",
		"a comment in the JSON": "// edited by hand\n" + base,
		"another daemon":        `{"Dhcp6": {}}`,
		"no hooks":              `{"Dhcp4": {}}`,
		"no HA hook":            strings.Replace(base, "libdhcp_ha.so", "libdhcp_stat_cmds.so", 1),
		"two relationships":     strings.Replace(base, `"high-availability": [{`, `"high-availability": [{"mode": "hot-standby", "peers": []}, {`, 1),
		"no peers":              strings.Replace(base, `"peers": [`, `"peers": [], "ignored": [`, 1),
		"peers of another type": strings.Replace(base, `"peers": [`, `"peers": {}, "ignored": [`, 1),
		"a peer without a URL":  strings.Replace(base, `, "url": "http://a-1.a-hl.ns.svc.cluster.local:8000/"`, "", 1),
		"a peer URL without a scheme": strings.Replace(base, `"http://a-1.a-hl.ns.svc.cluster.local:8000/"`,
			`"a-1.a-hl.ns.svc.cluster.local:8000"`, 1),
	} {
		if got, err := HAWireSettings([]byte(config)); err == nil {
			t.Errorf("%s: settings %s, want an error", name, got)
		}
	}
}

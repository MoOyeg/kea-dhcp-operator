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
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// schemeHTTPS is the scheme of a peer URL that takes TLS.
const schemeHTTPS = "https"

// HAWireSettings returns, from a rendered DHCPv4 configuration, an
// identifier of what its HA relationship needs its partner to agree on
// before the two can talk: the mode, each peer's name, role, URL scheme and
// port, and the TLS and authentication settings. Two configurations with the
// same identifier describe servers that reach each other; the hosts of the
// peer URLs are left out, because the pods replace the names the operator
// renders by addresses when they start.
//
// It reads a configuration back rather than a resource, so that the
// configuration a pod of an earlier operator release runs with can be
// compared with the one about to be rolled out.
func HAWireSettings(config []byte) (string, error) {
	var cfg struct {
		Dhcp4 *struct {
			Hooks []struct {
				Library    string `json:"library"`
				Parameters struct {
					HA []map[string]json.RawMessage `json:"high-availability"`
				} `json:"parameters"`
			} `json:"hooks-libraries"`
		} `json:"Dhcp4"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil || cfg.Dhcp4 == nil {
		return "", errors.New("not a DHCPv4 configuration in plain JSON")
	}
	var relationships []map[string]json.RawMessage
	for _, h := range cfg.Dhcp4.Hooks {
		if strings.HasSuffix(h.Library, "libdhcp_ha.so") {
			relationships = append(relationships, h.Parameters.HA...)
		}
	}
	if len(relationships) != 1 {
		return "", fmt.Errorf("the configuration has %d high-availability relationships, not one", len(relationships))
	}
	rel := relationships[0]

	// Settings a peer inherits from the relationship unless it has its own.
	shared := []string{"trust-anchor", "cert-file", "key-file", "require-client-certs", "basic-auth-user", "basic-auth-password", "basic-auth-password-file"}
	type peer struct {
		Name, Role, Scheme, Port string
		Secured                  map[string]string
	}
	wire := struct {
		Mode  string
		Peers []peer
	}{Mode: text(rel["mode"])}
	var peers []map[string]json.RawMessage
	if err := json.Unmarshal(rel["peers"], &peers); err != nil || len(peers) == 0 {
		return "", errors.New("the high-availability relationship lists no peers")
	}
	for _, p := range peers {
		u, err := url.Parse(text(p["url"]))
		if err != nil || (u.Scheme != socketTypeHTTP && u.Scheme != schemeHTTPS) || u.Host == "" {
			return "", fmt.Errorf("the URL of HA peer %s cannot be read", text(p["name"]))
		}
		port := u.Port()
		if port == "" && u.Scheme == schemeHTTPS {
			port = "443"
		} else if port == "" {
			port = "80"
		}
		entry := peer{Name: text(p["name"]), Role: text(p["role"]), Scheme: u.Scheme, Port: port, Secured: map[string]string{}}
		for _, key := range shared {
			v, ok := p[key]
			if !ok {
				v, ok = rel[key]
			}
			if ok {
				entry.Secured[key] = string(v)
			}
		}
		wire.Peers = append(wire.Peers, entry)
	}
	sort.Slice(wire.Peers, func(i, j int) bool { return wire.Peers[i].Name < wire.Peers[j].Name })
	data, err := json.Marshal(wire)
	if err != nil {
		return "", err
	}
	return ComputeHash(data), nil
}

// text returns a JSON string's value, or the raw JSON of anything else.
func text(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return string(raw)
	}
	return s
}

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

package controller

import (
	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
)

// dhcp4PreProbeHash returns the configuration hash template revisions before
// 6 put on the pod template for this spec, or "" if it does not render. See
// configHashes.
func dhcp4PreProbeHash(renderer *kea.Dhcp4ConfigRenderer, server *keav1alpha1.KeaDhcp4Server, replicas int32, haEnabled bool) string {
	legacy := *renderer
	legacy.OmitProbeSocket = true
	plan, configJSON, _, err := renderDhcp4(&legacy, server, replicas, haEnabled)
	switch {
	case err != nil:
		return ""
	case plan != nil:
		return plan.hash
	}
	return kea.ComputeHash(configJSON)
}

// dhcp6PreProbeHash is dhcp4PreProbeHash for DHCPv6.
func dhcp6PreProbeHash(renderer *kea.Dhcp6ConfigRenderer, server *keav1alpha1.KeaDhcp6Server) string {
	legacy := *renderer
	legacy.OmitProbeSocket = true
	configJSON, _, err := renderDhcp6(&legacy, server)
	if err != nil {
		return ""
	}
	return kea.ComputeHash(configJSON)
}

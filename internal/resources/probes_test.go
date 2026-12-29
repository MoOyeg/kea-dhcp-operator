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

package resources

import (
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/openshift/ocp-kea-dhcp/internal/health"
)

// Every Kea container but the deprecated Control Agent's gets the three
// probes, with explicit timing; liveness never checks more than the process.
func TestKeaContainersHaveProbes(t *testing.T) {
	two := int32(2)
	templates := map[string]corev1.PodTemplateSpec{
		"statefulset-dhcp4": BuildStatefulSet(StatefulSetParams{CRName: testCRName, Namespace: testNamespace,
			Component: ComponentDhcp4, Command: DefaultCommandForComponent(ComponentDhcp4), ConfigFileName: ConfigFileName(ComponentDhcp4),
			Replicas: &two, ConfigHash: testConfigHash, ConfigMapNames: map[int]string{0: testCM0, 1: testCM1}}).Spec.Template,
	}
	for _, comp := range []string{ComponentDhcp4, ComponentDhcp6, ComponentDdns, ComponentCtrlAgent} {
		templates["deployment-"+comp] = BuildDeployment(DeploymentParams{CRName: testCRName, Namespace: testNamespace,
			Component: comp, Command: DefaultCommandForComponent(comp), ConfigFileName: ConfigFileName(comp),
			ConfigMapName: testDeployConfigMap, ConfigHash: testConfigHash}).Spec.Template
	}
	// A DHCPv6 server with an HA relationship runs as a Deployment.
	templates["deployment-"+ComponentDhcp6+"-ha"] = BuildDeployment(DeploymentParams{CRName: testCRName, Namespace: testNamespace,
		Component: ComponentDhcp6, Command: DefaultCommandForComponent(ComponentDhcp6), ConfigFileName: ConfigFileName(ComponentDhcp6),
		ConfigMapName: testDeployConfigMap, ConfigHash: testConfigHash, HighAvailability: true}).Spec.Template
	for name, tmpl := range templates {
		t.Run(name, func(t *testing.T) {
			c := tmpl.Spec.Containers[0]
			port := health.Port(c.Name)
			if port == 0 {
				if c.StartupProbe != nil || c.LivenessProbe != nil || c.ReadinessProbe != nil {
					t.Error("the Control Agent got probes")
				}
				return
			}
			for kind, p := range map[string]*corev1.Probe{"startup": c.StartupProbe, "liveness": c.LivenessProbe, "readiness": c.ReadinessProbe} {
				if p == nil || p.Exec == nil {
					t.Fatalf("%s probe missing or not exec: %+v", kind, p)
				}
				if p.TimeoutSeconds == 0 || p.PeriodSeconds == 0 || p.FailureThreshold == 0 || p.SuccessThreshold == 0 {
					t.Errorf("%s probe timing is not explicit: %+v", kind, p)
				}
			}
			if !reflect.DeepEqual(c.LivenessProbe.Exec.Command, health.LivenessCommand(port)) ||
				!reflect.DeepEqual(c.StartupProbe.Exec.Command, health.LivenessCommand(port)) {
				t.Errorf("startup/liveness must only check that Kea answers: %q", c.LivenessProbe.Exec.Command)
			}
			// The kubelet's timeout leaves wget time to report its own, and
			// the liveness probe finishes within its period.
			if c.LivenessProbe.TimeoutSeconds <= health.LivenessTimeoutSeconds || c.StartupProbe.TimeoutSeconds != c.LivenessProbe.TimeoutSeconds ||
				c.LivenessProbe.TimeoutSeconds >= c.LivenessProbe.PeriodSeconds || c.ReadinessProbe.TimeoutSeconds <= health.RequestTimeoutSeconds {
				t.Errorf("probe timeouts: startup %d, liveness %d (period %d), readiness %d", c.StartupProbe.TimeoutSeconds,
					c.LivenessProbe.TimeoutSeconds, c.LivenessProbe.PeriodSeconds, c.ReadinessProbe.TimeoutSeconds)
			}
			// Only a server with an HA relationship waits for it: every
			// StatefulSet, and a Deployment built for one.
			ha := strings.HasPrefix(name, "statefulset-") || strings.HasSuffix(name, "-ha")
			if !reflect.DeepEqual(c.ReadinessProbe.Exec.Command, health.ReadinessCommand(c.Name, ha)) {
				t.Errorf("readiness command %q", c.ReadinessProbe.Exec.Command)
			}
			if joins := strings.Contains(strings.Join(c.ReadinessProbe.Exec.Command, " "), health.ReasonHAJoining); joins != ha {
				t.Errorf("readiness waits for the HA partner = %v, want %v", joins, ha)
			}
		})
	}
}

// HA peers reach each other through the per-pod Services, which must not
// depend on readiness.
func TestPerPodServicePublishesNotReadyAddresses(t *testing.T) {
	svc := BuildPerPodService(ServiceParams{Namespace: testNamespace, CRName: testCRName, Component: ComponentDhcp4, Port: 8000}, 0)
	if !svc.Spec.PublishNotReadyAddresses {
		t.Error("per-pod Service does not publish not-ready addresses")
	}
}

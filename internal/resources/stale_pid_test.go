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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

const testConfigHash = "hash"

// Every Kea container must remove stale PID files from /var/run/kea in its
// own command, before it execs Kea, so that every container start (not only
// the first one in a pod) is covered (#22).
func TestEveryKeaStartRemovesStalePIDFiles(t *testing.T) {
	templates := templateFixtures()
	for _, comp := range []string{ComponentDhcp6, ComponentDdns, ComponentCtrlAgent} {
		templates["deployment-"+comp] = BuildDeployment(DeploymentParams{CRName: testCRName, Namespace: testNamespace,
			Component: comp, Command: DefaultCommandForComponent(comp), ConfigFileName: ConfigFileName(comp),
			ConfigMapName: testDeployConfigMap, ConfigHash: testConfigHash}).Spec.Template
	}
	// The StatefulSet's NAD branch without static peer addresses.
	two := int32(2)
	templates["statefulset-nad-auto"] = BuildStatefulSet(StatefulSetParams{CRName: testCRName, Namespace: testNamespace,
		Component: ComponentDhcp4, Command: DefaultCommandForComponent(ComponentDhcp4), ConfigFileName: ConfigFileName(ComponentDhcp4),
		Replicas: &two, ConfigHash: testConfigHash, ConfigMapNames: map[int]string{0: testCM0, 1: testCM1},
		NADInterface: testNADIface, NADSubnet: testNADSubnet}).Spec.Template

	for name, tmpl := range templates {
		t.Run(name, func(t *testing.T) {
			var kea *corev1.Container
			for i, c := range tmpl.Spec.Containers {
				if strings.HasPrefix(c.Name, "dhcp") || c.Name == ComponentCtrlAgent || c.Name == ComponentDdns {
					kea = &tmpl.Spec.Containers[i]
				}
			}
			if kea == nil {
				t.Fatalf("no Kea container in %v", tmpl.Spec.Containers)
			}
			if len(kea.Command) != 3 || kea.Command[0] != "sh" || kea.Command[1] != "-c" {
				t.Fatalf("Kea container command %q is not a shell script", kea.Command)
			}
			script := kea.Command[2]
			rm, exec := strings.Index(script, RemoveStalePIDFiles), strings.LastIndex(script, "exec ")
			if rm < 0 || exec < 0 || rm > exec {
				t.Errorf("command does not remove stale PID files before exec'ing Kea:\n%s", script)
			}
			if strings.Count(script, "exec ") != 1 {
				t.Errorf("command execs %d times, want once:\n%s", strings.Count(script, "exec "), script)
			}
		})
	}
}

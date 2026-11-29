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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// TestKeaRestartsInPlaceWithStalePIDFile restarts kea-dhcp4 inside the same
// container, with /var/run/kea kept, as a node reboot or a container restart
// does to a pod (#22). Kea's PID file from the first start is left behind;
// Kea is PID 1 again, so it finds "itself" running. The commands the operator
// renders for a Deployment and a StatefulSet must start Kea again; a plain
// "kea-dhcp4 -c" start, as a control, must not. It runs with
// KEA_CONFIG_CHECK=1 (see keaContainerCheck).
func TestKeaRestartsInPlaceWithStalePIDFile(t *testing.T) {
	k := keaContainerCheck(t)
	image := k.image(t, resources.ComponentDhcp4)
	podman := func(args ...string) (string, error) {
		out, err := exec.Command(k.podman, args...).CombinedOutput()
		return string(out), err
	}

	data, err := NewDhcp4ConfigRenderer(&keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{"*"}, DHCPSocketType: testDHCPSocketUDP},
		Subnet4:          []keav1alpha1.Subnet4{{ID: 1, Subnet: "10.88.0.0/16"}},
	}).RenderJSON()
	if err != nil {
		t.Fatal(err)
	}
	cfgDir := t.TempDir()
	cfgFile := resources.ConfigFileName(resources.ComponentDhcp4)
	if err := os.WriteFile(filepath.Join(cfgDir, cfgFile), data, 0o644); err != nil {
		t.Fatal(err)
	}

	keaCommand := func(tmpl corev1.PodTemplateSpec) []string {
		for _, c := range tmpl.Spec.Containers {
			if c.Name == resources.ComponentDhcp4 {
				return c.Command
			}
		}
		t.Fatal("no dhcp4 container")
		return nil
	}
	two := int32(2)
	cases := []struct {
		name    string
		command []string
		restart bool // Kea must come back after the in-place restart
	}{
		{"Deployment command", keaCommand(resources.BuildDeployment(resources.DeploymentParams{
			CRName: "pid", Namespace: "default", Component: resources.ComponentDhcp4,
			Command: resources.DefaultCommandForComponent(resources.ComponentDhcp4), ConfigFileName: cfgFile,
			ConfigMapName: "pid-cfg", ConfigHash: "h"}).Spec.Template), true},
		{"StatefulSet command", keaCommand(resources.BuildStatefulSet(resources.StatefulSetParams{
			CRName: "pid", Namespace: "default", Component: resources.ComponentDhcp4,
			Command: resources.DefaultCommandForComponent(resources.ComponentDhcp4), ConfigFileName: cfgFile,
			Replicas: &two, ConfigHash: "h", ConfigMapNames: map[int]string{0: "a", 1: "b"}}).Spec.Template), true},
		{"control: plain kea-dhcp4 -c", []string{resources.DefaultCommandForComponent(resources.ComponentDhcp4),
			"-c", resources.ConfigMountPath + "/" + cfgFile}, false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runDir := t.TempDir()
			entrypoint, err := json.Marshal(tc.command)
			if err != nil {
				t.Fatal(err)
			}
			name := fmt.Sprintf("kea-pid-%d-%d", time.Now().UnixNano()%1_000_000, i)
			if out, err := podman("run", "-d", "--name", name,
				"--cap-add=NET_RAW", "--cap-add=NET_BIND_SERVICE",
				"-v", cfgDir+":"+resources.ConfigMountPath+":ro,z", "-v", runDir+":"+resources.RunMountPath+":z",
				"--entrypoint", string(entrypoint), image); err != nil {
				t.Fatalf("starting Kea: %v\n%s", err, out)
			}
			t.Cleanup(func() {
				if t.Failed() {
					logs, _ := podman("logs", name)
					t.Logf("--- logs ---\n%s", logs)
				}
				_, _ = podman("rm", "-f", name)
			})
			starts := func() int {
				logs, _ := podman("logs", name)
				return strings.Count(logs, "DHCP4_STARTED")
			}
			waitFor := func(cond func() bool, what string) {
				t.Helper()
				for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
					if cond() {
						return
					}
				}
				t.Fatalf("timed out waiting for %s", what)
			}
			waitFor(func() bool { return starts() == 1 }, "the first start")
			pids, _ := filepath.Glob(filepath.Join(runDir, "*.pid"))
			if len(pids) == 0 {
				t.Fatal("Kea wrote no PID file to /var/run/kea; the test would not exercise a stale one")
			}

			// SIGKILL leaves the PID file behind; start the same container
			// again, with the same /var/run/kea.
			if out, err := podman("kill", name); err != nil {
				t.Fatalf("killing Kea: %v\n%s", err, out)
			}
			if out, err := podman("start", name); err != nil {
				t.Fatalf("restarting the container: %v\n%s", err, out)
			}
			if tc.restart {
				waitFor(func() bool { return starts() == 2 }, "Kea to start again after the in-place restart")
				return
			}
			waitFor(func() bool {
				logs, _ := podman("logs", name)
				return strings.Contains(logs, "DHCP4_ALREADY_RUNNING")
			}, "the control to reproduce DHCP4_ALREADY_RUNNING")
			if starts() != 1 {
				t.Errorf("the control started Kea again; the stale PID file did not block it, so the test proves nothing")
			}
		})
	}
}

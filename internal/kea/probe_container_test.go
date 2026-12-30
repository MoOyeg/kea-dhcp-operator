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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// Podman may start Kea before IPv6 duplicate address detection completes.
func probeIPv6Interfaces(iface string) keav1alpha1.InterfacesConfig {
	retries, delay, requireAll := int32(15), int32(1000), true
	return keav1alpha1.InterfacesConfig{
		Interfaces: []string{iface}, ServiceSocketsRequireAll: &requireAll,
		ServiceSocketsMaxRetries: &retries, ServiceSocketsRetryWaitTime: &delay,
	}
}

// TestProbesAgainstKea runs the probe commands and the operator's status
// command in the shipped Kea images, against the configuration the operator
// renders: the probe socket is there, the readiness script matches Kea's
// formatting, and the operator reads the same verdict as the probe. It runs
// with KEA_CONFIG_CHECK=1 (see keaContainerCheck).
func TestProbesAgainstKea(t *testing.T) {
	k := keaContainerCheck(t)
	podman := func(args ...string) (string, error) {
		out, err := exec.Command(k.podman, args...).CombinedOutput()
		return string(out), err
	}
	udp := keav1alpha1.InterfacesConfig{Interfaces: []string{"*"}, DHCPSocketType: testDHCPSocketUDP}
	render := map[string]func() ([]byte, error){
		resources.ComponentDhcp4: NewDhcp4ConfigRenderer(&keav1alpha1.KeaDhcp4ServerSpec{InterfacesConfig: udp,
			Subnet4: []keav1alpha1.Subnet4{{ID: 1, Subnet: "10.88.0.0/16"}}}).RenderJSON,
		resources.ComponentDhcp6: NewDhcp6ConfigRenderer(&keav1alpha1.KeaDhcp6ServerSpec{
			InterfacesConfig: probeIPv6Interfaces("*")}).RenderJSON,
		resources.ComponentDdns: NewDdnsConfigRenderer(&keav1alpha1.KeaDhcpDdnsSpec{IPAddress: "127.0.0.1"}).RenderJSON,
	}

	for component, renderJSON := range render {
		t.Run(component, func(t *testing.T) {
			data, err := renderJSON()
			if err != nil {
				t.Fatal(err)
			}
			cfgDir, runDir := t.TempDir(), t.TempDir()
			if err := os.Chmod(runDir, 0o750); err != nil {
				t.Fatal(err)
			}
			cfg := resources.ConfigFileName(component)
			if err := os.WriteFile(filepath.Join(cfgDir, cfg), data, 0o644); err != nil {
				t.Fatal(err)
			}
			name := fmt.Sprintf("kea-probe-%s-%d", component, time.Now().UnixNano()%1_000_000)
			if out, err := podman("run", "-d", "--name", name, "--cap-add=NET_RAW", "--cap-add=NET_BIND_SERVICE",
				"-v", cfgDir+":"+resources.ConfigMountPath+":ro,z", "-v", runDir+":"+resources.RunMountPath+":z",
				"--entrypoint", resources.DefaultCommandForComponent(component), k.image(t, component),
				"-c", resources.ConfigMountPath+"/"+cfg); err != nil {
				t.Fatalf("starting Kea: %v\n%s", err, out)
			}
			t.Cleanup(func() {
				if t.Failed() {
					logs, _ := podman("logs", name)
					t.Logf("--- logs ---\n%s", logs)
				}
				_, _ = podman("rm", "-f", name)
			})
			run := func(cmd []string) (string, error) { return podman(append([]string{podmanExec, name}, cmd...)...) }
			port := health.Port(component)

			// Startup: wait for the liveness command, which is the startup probe.
			deadline := time.Now().Add(20 * time.Second)
			for {
				if _, err := run(health.LivenessCommand(port)); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the startup/liveness probe never succeeded")
				}
				time.Sleep(300 * time.Millisecond)
			}
			for {
				out, err := run(health.ReadinessCommand(component, false))
				if err == nil {
					break
				}
				if component != resources.ComponentDhcp6 || time.Now().After(deadline) {
					t.Fatalf("readiness probe failed: %v\n%s", err, out)
				}
				time.Sleep(300 * time.Millisecond)
			}
			assess := func() health.Assessment {
				t.Helper()
				out, err := podman(podmanExec, name, "sh", "-c", strings.Join(quoteAll(health.StatusCommand(port)), " ")+" 2>/dev/null")
				if err != nil {
					t.Fatalf("status command: %v\n%s", err, out)
				}
				s, err := health.Parse([]byte(out))
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				return health.Assess(s, health.ChecksDHCPService(component), false)
			}
			if a := assess(); !a.Ready {
				t.Fatalf("the operator reads a healthy server as %+v", a)
			}
			if !health.ChecksDHCPService(component) {
				return
			}

			// An administratively disabled server is not ready, for the probe
			// and for the operator alike; enabling it again makes it ready.
			command := func(c string) {
				t.Helper()
				if out, err := run([]string{"wget", "-q", "-O-", "--header", "Content-Type: application/json",
					"--post-data", `{"command":"` + c + `"}`, fmt.Sprintf("http://127.0.0.1:%d/", port)}); err != nil {
					t.Fatalf("%s: %v\n%s", c, err, out)
				}
			}
			command("dhcp-disable")
			out, err := run(health.ReadinessCommand(component, false))
			if err == nil || !strings.HasPrefix(out, health.ReasonServiceDisabled+":") {
				t.Errorf("readiness probe on a disabled server: err %v, output %q; want a failure starting %s:", err, out, health.ReasonServiceDisabled)
			}
			if a := assess(); a.Ready || a.Reason != health.ReasonServiceDisabled {
				t.Errorf("the operator reads a disabled server as %+v", a)
			}
			command("dhcp-enable")
			if out, err := run(health.ReadinessCommand(component, false)); err != nil {
				t.Errorf("readiness probe after dhcp-enable: %v\n%s", err, out)
			}
		})
	}

	// Without Kea listening, every probe fails, and readiness says why.
	t.Run("no Kea", func(t *testing.T) {
		image := k.image(t, resources.ComponentDhcp4)
		name := fmt.Sprintf("kea-probe-none-%d", time.Now().UnixNano()%1_000_000)
		if out, err := podman("run", "-d", "--name", name, "--entrypoint", "sleep", image, "120"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		t.Cleanup(func() { _, _ = podman("rm", "-f", name) })
		if out, err := podman(append([]string{podmanExec, name}, health.LivenessCommand(health.PortDhcp4)...)...); err == nil {
			t.Errorf("liveness probe succeeded without Kea: %s", out)
		}
		out, err := podman(append([]string{podmanExec, name}, health.ReadinessCommand(resources.ComponentDhcp4, false)...)...)
		if err == nil || !strings.HasPrefix(out, health.ReasonNotResponding+":") {
			t.Errorf("readiness probe without Kea: err %v, output %q", err, out)
		}
	})
}

const (
	podmanExec = "exec"
	podmanRun  = "run"
)

func quoteAll(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = "'" + a + "'"
	}
	return out
}

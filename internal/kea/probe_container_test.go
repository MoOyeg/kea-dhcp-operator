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
				out, err := run(health.ReadinessCommand(component))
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
				return health.Assess(s, health.ChecksDHCPService(component))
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
			out, err := run(health.ReadinessCommand(component))
			if err == nil || !strings.HasPrefix(out, health.ReasonServiceDisabled+":") {
				t.Errorf("readiness probe on a disabled server: err %v, output %q; want a failure starting %s:", err, out, health.ReasonServiceDisabled)
			}
			if a := assess(); a.Ready || a.Reason != health.ReasonServiceDisabled {
				t.Errorf("the operator reads a disabled server as %+v", a)
			}
			command("dhcp-enable")
			if out, err := run(health.ReadinessCommand(component)); err != nil {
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
		out, err := podman(append([]string{podmanExec, name}, health.ReadinessCommand(resources.ComponentDhcp4)...)...)
		if err == nil || !strings.HasPrefix(out, health.ReasonNotResponding+":") {
			t.Errorf("readiness probe without Kea: err %v, output %q", err, out)
		}
	})
}

const podmanExec = "exec"

func quoteAll(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = "'" + a + "'"
	}
	return out
}

func TestAuthenticatedProbesAgainstKea(t *testing.T) {
	k := keaContainerCheck(t)
	if os.Getenv("KEA_IMAGE_TAG") != "3.2.1" {
		t.Skip("requires the ISC 3.2.1 images")
	}
	network := fmt.Sprintf("kea-auth-%d", os.Getpid())
	if out, err := exec.Command(k.podman, "network", "create", "--internal", "--ipv6", network).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Cleanup(func() {
		if err := exec.Command(k.podman, "network", "rm", network).Run(); err != nil {
			t.Error(err)
		}
	})
	for _, component := range []string{resources.ComponentDhcp4, resources.ComponentDhcp6, resources.ComponentDdns} {
		t.Run(component, func(t *testing.T) {
			image := k.image(t, component)
			container := keav1alpha1.ContainerConfig{Image: image}
			var data []byte
			var err error
			switch component {
			case resources.ComponentDhcp4:
				data, err = NewDhcp4ConfigRenderer(&keav1alpha1.KeaDhcp4ServerSpec{Container: container, InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{"eth0"}, DHCPSocketType: testDHCPSocketUDP}}).RenderJSON()
			case resources.ComponentDhcp6:
				data, err = NewDhcp6ConfigRenderer(&keav1alpha1.KeaDhcp6ServerSpec{Container: container, InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{"eth0"}}}).RenderJSON()
			case resources.ComponentDdns:
				data, err = NewDdnsConfigRenderer(&keav1alpha1.KeaDhcpDdnsSpec{Container: container, IPAddress: testLoopbackIP}).RenderJSON()
			}
			if err != nil {
				t.Fatal(err)
			}
			cfg := resources.ConfigFileName(component)
			c := resources.BuildDeployment(resources.DeploymentParams{Component: component, Image: image, Command: resources.DefaultCommandForComponent(component), ConfigFileName: cfg}).Spec.Template.Spec.Containers[0]
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, cfg), data, 0600); err != nil {
				t.Fatal(err)
			}
			name := fmt.Sprintf("%s-%s", network, component)
			if c.SecurityContext.RunAsGroup == nil {
				t.Fatal("missing Kea group")
			}
			args := []string{"run", "-d", "-v", t.TempDir() + ":/var/run/kea:z", "-v", t.TempDir() + ":/var/lib/kea:z", "--network", network, "--name", name, "--cap-drop=ALL", "--user", fmt.Sprintf("0:%d", *c.SecurityContext.RunAsGroup), "-v", dir + ":/etc/kea:ro,z"}
			for _, capability := range c.SecurityContext.Capabilities.Add {
				args = append(args, "--cap-add", string(capability))
			}
			args = append(args, "--entrypoint", c.Command[0], image)
			if out, err := exec.Command(k.podman, append(args, c.Command[1:]...)...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			t.Cleanup(func() {
				if t.Failed() {
					out, _ := exec.Command(k.podman, "logs", name).CombinedOutput()
					t.Log(string(out))
				}
				if err := exec.Command(k.podman, "rm", "-f", name).Run(); err != nil {
					t.Error(err)
				}
			})
			run := func(cmd []string) ([]byte, error) {
				return exec.Command(k.podman, append([]string{podmanExec, name}, cmd...)...).CombinedOutput()
			}
			deadline := time.Now().Add(20 * time.Second)
			for {
				if _, err := run(c.ReadinessProbe.Exec.Command); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("readiness probe timed out")
				}
				time.Sleep(300 * time.Millisecond)
			}
			if _, err := run(c.LivenessProbe.Exec.Command); err != nil {
				t.Fatal(err)
			}
			port := health.Port(component)
			if _, err := run(health.StatusCommand(port)); err == nil {
				t.Fatal("anonymous status-get succeeded")
			}
			out, err := run(health.AuthStatus(port))
			if err != nil {
				t.Fatal(err)
			}
			status, err := health.Parse(out)
			if err != nil || !health.Assess(status, health.ChecksDHCPService(component)).Ready {
				t.Fatalf("status-get: %v %s", err, out)
			}
		})
	}
}

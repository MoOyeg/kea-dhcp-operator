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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/openshift/ocp-kea-dhcp/internal/harollout"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/leasefile"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// The upgrade tests run the pods of a DHCPv4 HA pair as podman pods built
// from the objects the operator writes: the StatefulSet's pod template (init
// container, command, capabilities, volumes and mounts) and the per-ordinal
// ConfigMaps. The pair starts from what v0.0.40 wrote for the fixture
// (internal/controller/testdata/workload-golden-rev5) and is replaced, pod
// by pod, by what this operator writes for the same resource
// (testdata/workload-golden).
//
// Two things are adapted, in both revisions alike: the subnet and pool are
// those of the podman network, so that DHCP clients on it are served, and the
// HA timers are the short ones of the other container tests. A scenario may
// add settings of its own, which it names. Everything else is as written.
//
// DHCP clients are BusyBox udhcpc processes with a client identifier each.
// Nothing in these tests talks to a legacy server except DHCP clients and
// its HA partner: what the operator learns about it comes from the two
// commands it runs in the pod, as in a cluster.

const (
	upgradeFixture  = "dhcp4-ha-no-control-socket"
	legacyGolden    = "workload-golden-rev5"
	currentGolden   = "workload-golden"
	upgradeLeases   = 12
	targetSettings  = "settings-of-the-new-template"
	dhcp4Container  = resources.ComponentDhcp4
	fixtureSubnet   = "192.0.2.0/24"
	fixturePool     = "192.0.2.10 - 192.0.2.100"
	fixtureHAMode   = `"mode": "load-balancing",`
	fixtureDhcp4Key = `"Dhcp4": {`

	containerNotRunning = "the container is not running"
)

// goldenWorkload is what one operator release writes for the fixture.
type goldenWorkload struct {
	label   string
	sts     *appsv1.StatefulSet
	configs map[string]string // ConfigMap name to configuration
}

func loadGoldenWorkload(t *testing.T, dir, label string) *goldenWorkload {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "controller", "testdata", dir, upgradeFixture+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	w := &goldenWorkload{label: label, configs: map[string]string{}}
	for _, doc := range strings.Split(string(data), "---\n") {
		kind, body, _ := strings.Cut(doc, "\n")
		switch strings.TrimPrefix(kind, "# ") {
		case "StatefulSet":
			w.sts = &appsv1.StatefulSet{}
			if err := yaml.Unmarshal([]byte(body), w.sts); err != nil {
				t.Fatal(err)
			}
		case "ConfigMap":
			cm := &corev1.ConfigMap{}
			if err := yaml.Unmarshal([]byte(body), cm); err != nil {
				t.Fatal(err)
			}
			w.configs[cm.Name] = cm.Data[resources.ConfigFileName(resources.ComponentDhcp4)]
		}
	}
	if w.sts == nil || len(w.configs) != 2 {
		t.Fatalf("%s: StatefulSet %v and %d ConfigMaps", dir, w.sts != nil, len(w.configs))
	}
	return w
}

// kea returns the pod template's Kea container.
func (w *goldenWorkload) kea() corev1.Container {
	for _, c := range w.sts.Spec.Template.Spec.Containers {
		if c.Name == dhcp4Container {
			return c
		}
	}
	panic("no dhcp4 container in the pod template")
}

// legacy: the template has no probes, so nothing can be asked of its pods.
func (w *goldenWorkload) legacy() bool { return w.kea().ReadinessProbe == nil }

// upgradePair is the pair and the StatefulSet controller that replaces its
// pods under the partition harollout.Decide returns. It is also the Observer
// Decide reads the servers through.
type upgradePair struct {
	t       *testing.T
	podman  string
	image   string
	id      string
	network string
	prefix  string
	// extra is Dhcp4 settings a scenario adds to every configuration, as
	// JSON members; "" adds nothing.
	extra string

	old, new *goldenWorkload
	// pods by ordinal: the workload each runs.
	pods            [2]*goldenWorkload
	current, update *goldenWorkload
	partition       int
	replaced        []int

	// truth is the address each client holds, by client number.
	truth map[int]string

	// first is what the next decision reads of a server instead of asking
	// it, by ordinal; see firstAnswer.
	first map[int]harollout.Observation
}

func newUpgradePair(t *testing.T, k keaContainers, extra string) *upgradePair {
	t.Helper()
	p := &upgradePair{t: t, podman: k.podman, image: k.image(t, resources.ComponentDhcp4),
		id: fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000), extra: extra, truth: map[int]string{}, partition: 2}
	p.old = loadGoldenWorkload(t, legacyGolden, "v0.0.40")
	p.new = loadGoldenWorkload(t, currentGolden, "current")
	if !p.old.legacy() || p.new.legacy() {
		t.Fatalf("probes: the v0.0.40 template has them %t, the current one %t", !p.old.legacy(), !p.new.legacy())
	}
	p.current, p.update = p.old, p.old
	p.network = "kea-up-" + p.id
	var out string
	var err error
	for third := 100 + int(time.Now().UnixNano()%60); third < 200; third++ {
		p.prefix = fmt.Sprintf("10.89.%d", third)
		if out, err = p.run("network", "create", "--subnet", p.prefix+".0/24", p.network); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("creating a podman network: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		for i := range p.pods {
			if t.Failed() {
				logs, _ := p.run("logs", "--tail", "80", p.containerName(i))
				t.Logf("--- logs of server %d ---\n%s", i, logs)
			}
			_, _ = p.run("pod", "rm", "-f", "-t", "1", p.podName(i))
		}
		_, _ = p.run("rm", "-f", "-t", "1", p.clientsName())
		_, _ = p.run("network", "rm", "-f", p.network)
	})

	// As the StatefulSet's Parallel pod management does: both pods at once.
	for i := range p.pods {
		p.createPod(i)
	}
	for i := range p.pods {
		p.startContainers(i, p.old)
	}
	if out, err := p.run("run", "-d", "--name", p.clientsName(), "--network", p.network, "--cap-add=NET_RAW", "--cap-add=NET_ADMIN",
		"--entrypoint", "sh", p.image, "-c",
		`printf '#!/bin/sh\n[ "$1" = bound ] && echo "bound $ip $serverid"\nexit 0\n' > /tmp/bound
printf '#!/bin/sh\n[ "$1" = bound ] && { kill -USR2 $PPID; (sleep 1; kill $PPID) >/dev/null 2>&1 & }\nexit 0\n' > /tmp/release
chmod +x /tmp/bound /tmp/release; exec sleep 86400`); err != nil {
		t.Fatalf("starting the DHCP clients' container: %v\n%s", err, out)
	}
	return p
}

func (p *upgradePair) run(args ...string) (string, error) {
	out, err := exec.Command(p.podman, args...).CombinedOutput()
	return string(out), err
}

func (p *upgradePair) podName(i int) string       { return fmt.Sprintf("kea-up-%s-%d", p.id, i) }
func (p *upgradePair) containerName(i int) string { return p.podName(i) + "-" + dhcp4Container }
func (p *upgradePair) clientsName() string        { return "kea-up-" + p.id + "-clients" }
func (p *upgradePair) ip(i int) string            { return fmt.Sprintf("%s.%d", p.prefix, 10+i) }

// adapt fits a rendered configuration to the test network; see the comment
// at the top of the file.
func (p *upgradePair) adapt(conf string) string {
	p.t.Helper()
	edits := [][2]string{
		{fixtureSubnet, p.prefix + ".0/24"},
		{fixturePool, p.prefix + ".100 - " + p.prefix + ".199"},
		{fixtureHAMode, fixtureHAMode + fmt.Sprintf(` "heartbeat-delay": %d, "max-response-delay": %d, "max-ack-delay": 1000, "max-unacked-clients": 0,`,
			haHeartbeatDelay, haMaxResponseDelay)},
	}
	if p.extra != "" {
		edits = append(edits, [2]string{fixtureDhcp4Key, fixtureDhcp4Key + " " + p.extra + ","})
	}
	for _, e := range edits {
		if strings.Count(conf, e[0]) != 1 {
			p.t.Fatalf("the rendered configuration has %q %d times, want once", e[0], strings.Count(conf, e[0]))
		}
		conf = strings.Replace(conf, e[0], e[1], 1)
	}
	return conf
}

// createPod creates the pod of ordinal i without containers: its network
// namespace, its address, and the name its per-pod Service has in the
// cluster, which the peers' init containers look up.
func (p *upgradePair) createPod(i int) {
	p.t.Helper()
	sts := p.old.sts
	hostname := fmt.Sprintf("%s-%d", sts.Name, i)
	for _, args := range [][]string{
		{"pod", "create", "--name", p.podName(i), "--network", p.network, "--ip", p.ip(i), "--hostname", hostname,
			"--network-alias", fmt.Sprintf("%s.%s.svc.cluster.local", hostname, sts.Namespace)},
		{"pod", "start", p.podName(i)},
	} {
		if out, err := p.run(args...); err != nil {
			p.t.Fatalf("podman %s: %v\n%s", strings.Join(args[:2], " "), err, out)
		}
	}
}

// startContainers runs the init containers and the Kea container of w's pod
// template in the pod of ordinal i, with new, empty emptyDir volumes.
func (p *upgradePair) startContainers(i int, w *goldenWorkload) {
	p.t.Helper()
	spec := w.sts.Spec.Template.Spec
	dirs := map[string]string{}
	for _, v := range spec.Volumes {
		dir := p.t.TempDir()
		if err := os.Chmod(dir, 0o777); err != nil {
			p.t.Fatal(err)
		}
		switch {
		case v.EmptyDir != nil:
		case v.ConfigMap != nil:
			conf, ok := w.configs[v.ConfigMap.Name]
			if !ok {
				p.t.Fatalf("the pod template mounts ConfigMap %s, which the golden file does not have", v.ConfigMap.Name)
			}
			if err := os.WriteFile(filepath.Join(dir, resources.ConfigFileName(resources.ComponentDhcp4)), []byte(p.adapt(conf)), 0o644); err != nil {
				p.t.Fatal(err)
			}
		default:
			p.t.Fatalf("volume %s of the pod template is of a kind the test does not provide", v.Name)
		}
		dirs[v.Name] = dir
	}
	args := func(c corev1.Container, extra ...string) []string {
		a := append([]string{podmanRun}, extra...)
		a = append(a, "--pod", p.podName(i))
		if sc := c.SecurityContext; sc != nil && sc.Capabilities != nil {
			for _, d := range sc.Capabilities.Drop {
				a = append(a, "--cap-drop="+string(d))
			}
			for _, add := range sc.Capabilities.Add {
				a = append(a, "--cap-add="+string(add))
			}
		}
		for _, m := range c.VolumeMounts {
			opts := "z"
			if m.ReadOnly {
				opts = "ro,z"
			}
			a = append(a, "-v", dirs[m.Name]+":"+m.MountPath+":"+opts)
		}
		image := c.Image
		if c.Name == dhcp4Container {
			image = p.image
		}
		a = append(a, "--entrypoint", c.Command[0], image)
		return append(append(a, c.Command[1:]...), c.Args...)
	}
	for _, c := range spec.InitContainers {
		if out, err := p.run(args(c, "--rm")...); err != nil {
			p.t.Fatalf("init container %s of pod %d (%s template): %v\n%s", c.Name, i, w.label, err, out)
		}
	}
	if out, err := p.run(args(w.kea(), "-d", "--name", p.containerName(i))...); err != nil {
		p.t.Fatalf("starting Kea in pod %d (%s template): %v\n%s", i, w.label, err, out)
	}
	p.pods[i] = w
}

// replacePod does what the StatefulSet controller does to a pod: delete it
// and create it again from the pod template of w.
func (p *upgradePair) replacePod(i int, w *goldenWorkload) {
	p.t.Helper()
	if out, err := p.run("pod", "rm", "-f", "-t", "1", p.podName(i)); err != nil {
		p.t.Fatalf("removing pod %d: %v\n%s", i, err, out)
	}
	p.createPod(i)
	p.startContainers(i, w)
	p.replaced = append(p.replaced, i)
}

// exec runs a command in the Kea container of pod i the way the operator's
// exec does, and returns its standard output.
func (p *upgradePair) exec(i int, command []string) ([]byte, error) {
	cmd := exec.Command(p.podman, append([]string{podmanExec, p.containerName(i)}, command...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// started returns when the Kea container of pod i started, or the zero time
// when it is not running.
func (p *upgradePair) started(i int) time.Time {
	out, err := p.run("inspect", "-f", "{{.State.Running}} {{.State.StartedAt.Unix}}", p.containerName(i))
	f := strings.Fields(out)
	if err != nil || len(f) != 2 || f[0] != "true" {
		return time.Time{}
	}
	sec, _ := strconv.ParseInt(f[1], 10, 64)
	return time.Unix(sec, 0)
}

// ready is the kubelet's view of pod i: its container runs and its
// readiness probe, if the template has one, passes.
func (p *upgradePair) ready(i int) bool {
	if p.started(i).IsZero() {
		return false
	}
	probe := p.pods[i].kea().ReadinessProbe
	if probe == nil {
		return true
	}
	_, err := p.exec(i, probe.Exec.Command)
	return err == nil
}

// runningConfig is the configuration the server of pod i was started with,
// read as the operator reads it.
func (p *upgradePair) runningConfig(i int) ([]byte, error) {
	return p.exec(i, []string{"cat", resources.ConfigMountPath + "/" + resources.ConfigFileName(resources.ComponentDhcp4)})
}

func (p *upgradePair) Observe(i int) harollout.Observation {
	if o, ok := p.first[i]; ok {
		return o
	}
	if p.started(i).IsZero() {
		return harollout.Observation{NotRunning: containerNotRunning}
	}
	out, err := p.exec(i, health.StatusCommand(health.PortDhcp4))
	if err != nil {
		return harollout.Observation{NoAnswer: true}
	}
	s, err := health.Parse(out)
	if err != nil {
		return harollout.Observation{Err: err.Error()}
	}
	return harollout.Observation{Status: s}
}

func (p *upgradePair) Leases(i int) (int, error) {
	out, err := p.exec(i, health.LeaseCountCommand())
	if err != nil {
		return 0, err
	}
	return health.ParseLeaseCount(out)
}

// LeaseFiles reads the lease files of pod i with the operator's commands.
func (p *upgradePair) LeaseFiles(i int) (*leasefile.Snapshot, error) {
	if p.started(i).IsZero() {
		return nil, &leasefile.Unavailable{Reason: containerNotRunning}
	}
	config, err := p.runningConfig(i)
	if err != nil {
		return nil, &leasefile.Unavailable{Reason: err.Error()}
	}
	return leasefile.Read(config, func(command []string, _ int) ([]byte, error) {
		out, err := p.exec(i, command)
		if err != nil {
			return nil, &leasefile.Unavailable{Reason: err.Error()}
		}
		return out, nil
	})
}

// state is the HA state a server with a probe control socket reports.
func (p *upgradePair) state(i int) string {
	o := p.Observe(i)
	if o.Status == nil || len(o.Status.Args.HA) == 0 {
		return "unknown"
	}
	return o.Status.Args.HA[0].Servers.Local.State
}

// decide is the operator's part of a reconcile. Nothing is carried from one
// call to the next but the partition, which the StatefulSet stores: every
// call is an operator that has just started.
func (p *upgradePair) decide() harollout.Plan {
	p.t.Helper()
	in := harollout.Input{Observed: true, Settled: p.current == p.update, Partition: p.partition, PeerSettings: targetSettings}
	// What the configuration about to be rolled out needs of a partner.
	var want string
	for name, conf := range p.update.configs {
		if strings.HasSuffix(name, "-0") || strings.Contains(name, "-0-") {
			w, err := HAWireSettings([]byte(p.adapt(conf)))
			if err != nil {
				p.t.Fatal(err)
			}
			want = w
		}
	}
	if want == "" {
		p.t.Fatal("no configuration for ordinal 0 in the golden file")
	}
	for i, w := range p.pods {
		pod := harollout.Pod{Name: p.containerName(i), Present: true, AtTarget: w == p.update, Baseline: w == p.current,
			Active: true, Started: p.started(i), PeerSettings: targetSettings}
		if w.legacy() {
			// As the operator's legacyPeerSettings does.
			pod.Legacy, pod.PeerSettings = true, ""
			if config, err := p.runningConfig(i); err == nil {
				if have, err := HAWireSettings(config); err == nil && have == want {
					pod.PeerSettings = targetSettings
				} else if err == nil {
					pod.PeerSettings = "running-config:" + have
				}
			}
		}
		in.Pods = append(in.Pods, pod)
	}
	plan := harollout.Decide(in, p)
	p.first = nil
	p.partition = plan.Partition
	return plan
}

// firstAnswer has the next decision read server i as it first answers the
// operator's status command, which it waits for. A decision reads both
// pods' configurations and lease files, and under load takes longer than
// a state Kea leaves after haMaxResponseDelay: without this, the first
// decision may read a replacement only after it has stopped waiting for its
// partner. A reconcile set off by the pod's start reads it that soon.
func (p *upgradePair) firstAnswer(i int, timeout time.Duration) harollout.Observation {
	p.t.Helper()
	for end := time.Now().Add(timeout); ; time.Sleep(100 * time.Millisecond) {
		// Observe without first asking podman whether the container runs:
		// a server that answers does.
		if out, err := p.exec(i, health.StatusCommand(health.PortDhcp4)); err == nil {
			if s, err := health.Parse(out); err == nil && len(s.Args.HA) > 0 {
				o := harollout.Observation{Status: s}
				p.first = map[int]harollout.Observation{i: o}
				return o
			}
		}
		if time.Now().After(end) {
			p.t.Fatalf("server %d did not report an HA state within %s", i, timeout)
		}
	}
}

// newRevision is the new pod template stored in the StatefulSet with every
// pod behind the partition.
func (p *upgradePair) newRevision() {
	p.update, p.partition = p.new, 2
}

// statefulSet is one pass of the StatefulSet controller: from the highest
// ordinal down to the partition it replaces the first pod that does not run
// the update revision and stops at a pod that is not ready. A pod that can
// be asked is asked, before its partner is removed, whether it holds every
// lease the clients have.
func (p *upgradePair) statefulSet() {
	p.t.Helper()
	for i := len(p.pods) - 1; i >= p.partition; i-- {
		if p.pods[i] != p.update {
			if other := 1 - i; !p.pods[other].legacy() {
				p.wantRecords(other, fmt.Sprintf("server %d is about to be replaced", i))
			}
			p.replacePod(i, p.update)
			return
		}
		if !p.ready(i) {
			return
		}
	}
	for i := range p.pods {
		if p.pods[i] != p.update || !p.ready(i) {
			return
		}
	}
	p.current = p.update
}

// roll reconciles and lets the StatefulSet controller act until the rollout
// is over, and returns the reasons the operator gave on the way.
func (p *upgradePair) roll(timeout time.Duration) []string {
	p.t.Helper()
	var reasons []string
	last := ""
	for end := time.Now().Add(timeout); ; time.Sleep(300 * time.Millisecond) {
		plan := p.decide()
		if line := fmt.Sprintf("partition %d, %s/%s: %s", plan.Partition, plan.Phase, plan.Reason, plan.Message); line != last {
			p.t.Log(line)
			last = line
			reasons = append(reasons, plan.Reason)
		}
		if plan.Phase == harollout.Idle {
			return reasons
		}
		if time.Now().After(end) {
			p.t.Fatalf("the rollout did not complete in %s: %s", timeout, last)
		}
		p.statefulSet()
	}
}

// hold reconciles for d and fails when the partition leaves want. It
// returns every reason seen and the plan of the first reconcile that began
// once d had passed, so what the caller checks is what the operator decides
// after the whole window, not just before its end. A window that counts
// from a replacement starts when hold is called after the replacement.
func (p *upgradePair) hold(d time.Duration, want int) (harollout.Plan, map[string]bool) {
	p.t.Helper()
	seen := map[string]bool{}
	end := time.Now().Add(d)
	for {
		at := time.Now()
		plan := p.decide()
		seen[plan.Reason] = true
		if plan.Partition != want {
			p.t.Fatalf("partition %d, want it held at %d: %s/%s: %s", plan.Partition, want, plan.Phase, plan.Reason, plan.Message)
		}
		if !at.Before(end) {
			return plan, seen
		}
		p.statefulSet()
		time.Sleep(300 * time.Millisecond)
	}
}

// clientID is the DHCP client identifier of client n, as udhcpc takes it and
// as Kea prints it.
func clientID(n int) (option, text string) {
	return fmt.Sprintf("0x3d:0102000000%04x", n), fmt.Sprintf("01:02:00:00:00:%02x:%02x", n>>8, n&0xff)
}

const udhcpc = "udhcpc -i eth0 -n -q -f -t 3 -T 1 -s /tmp/bound -x "

// obtain has each client obtain or renew its lease, as often as it takes
// for a server to answer within timeout, and records the address. A client
// that already had a lease must be given the same address.
func (p *upgradePair) obtain(timeout time.Duration, clients ...int) {
	p.t.Helper()
	for _, n := range clients {
		option, _ := clientID(n)
		var out string
		var address string
		for end := time.Now().Add(timeout); ; {
			out, _ = p.run(podmanExec, p.clientsName(), "sh", "-c", udhcpc+option+" 2>&1")
			for _, line := range strings.Split(out, "\n") {
				if f := strings.Fields(line); len(f) == 3 && f[0] == "bound" {
					address = f[1]
				}
			}
			if address != "" {
				break
			}
			if time.Now().After(end) {
				p.t.Fatalf("client %d got no lease in %s:\n%s", n, timeout, out)
			}
		}
		if had, ok := p.truth[n]; ok && had != address {
			p.t.Fatalf("client %d, which holds %s, was given %s: its lease was not kept", n, had, address)
		}
		p.truth[n] = address
	}
}

// release has each client give its lease back with a DHCPRELEASE, which the
// server that receives it passes on to its partner, and waits until neither
// server's lease files record the lease any more. udhcpc releases a lease
// when it is signalled after binding, which its script does here, and sends
// the release from the leased address, which is configured for that long.
func (p *upgradePair) release(clients ...int) {
	p.t.Helper()
	for _, n := range clients {
		option, _ := clientID(n)
		address := p.truth[n]
		out, _ := p.run(podmanExec, p.clientsName(), "sh", "-c", "ip addr add "+address+"/24 dev eth0 && "+
			"udhcpc -i eth0 -n -f -t 3 -T 1 -s /tmp/release -r "+address+" -x "+option+" 2>&1; ip addr del "+address+"/24 dev eth0")
		delete(p.truth, n)
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			var held []int
			for i := range p.pods {
				if s, err := p.LeaseFiles(i); err != nil || s.Leases[address].Address != "" {
					held = append(held, i)
				}
			}
			if len(held) == 0 {
				break
			}
			if time.Now().After(end) {
				p.t.Fatalf("client %d released %s and the lease files of servers %v still record it:\n%s", n, address, held, out)
			}
		}
	}
}

func clients(from, n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = from + i
	}
	return out
}

// up waits for the pair to serve and has n clients obtain a lease. The last
// of them comes more than a minute after the servers started: a lease dated
// sooner after a server's start does not show the operator that the server
// has taken part in the pair since.
func (p *upgradePair) up(n int) {
	p.t.Helper()
	p.obtain(90*time.Second, clients(0, n-1)...)
	started, other := p.started(0), p.started(1)
	if started.IsZero() || other.IsZero() {
		p.t.Fatal("a server stopped while the clients obtained their leases")
	}
	if other.After(started) {
		started = other
	}
	time.Sleep(time.Until(started.Add(63 * time.Second)))
	p.obtain(30*time.Second, n-1)
}

// leaseRecord is a lease as lease4-get-all returns it.
type leaseRecord struct {
	Address  string `json:"ip-address"`
	ClientID string `json:"client-id"`
	CLTT     int64  `json:"cltt"`
	ValidLft int    `json:"valid-lft"`
	State    int    `json:"state"`
}

// live: the lease is a client's. Kea keeps a lease that was released or has
// expired for a while, with no lifetime left or in another state.
func (l leaseRecord) live() bool { return l.State == 0 && l.ValidLft > 0 }

// records returns the leases a server with a probe control socket holds in
// memory, by address.
func (p *upgradePair) records(i int) map[string]leaseRecord {
	p.t.Helper()
	out, err := p.exec(i, []string{"wget", "-q", "-O-", "--header", "Content-Type: application/json",
		"--post-data", `{"command":"lease4-get-all","arguments":{"subnets":[1]}}`, fmt.Sprintf("http://127.0.0.1:%d/", health.PortDhcp4)})
	if err != nil {
		p.t.Fatalf("lease4-get-all on server %d: %v", i, err)
	}
	var resp []struct {
		Result    int `json:"result"`
		Arguments struct {
			Leases []leaseRecord `json:"leases"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal(out, &resp); err != nil || len(resp) != 1 || (resp[0].Result != 0 && resp[0].Result != 3) {
		p.t.Fatalf("lease4-get-all on server %d: %v\n%s", i, err, out)
	}
	held := map[string]leaseRecord{}
	for _, l := range resp[0].Arguments.Leases {
		held[l.Address] = l
	}
	return held
}

// wantRecords checks that server i, which has a probe control socket, holds
// the lease of every client in memory, for that client.
func (p *upgradePair) wantRecords(i int, when string) map[string]leaseRecord {
	p.t.Helper()
	held := p.records(i)
	for n, address := range p.truth {
		_, id := clientID(n)
		if l, ok := held[address]; !ok || l.ClientID != id || !l.live() {
			p.t.Fatalf("%s: server %d has %+v for the lease %s of client %d (%s); it holds %d of %d leases",
				when, i, l, address, n, id, len(held), len(p.truth))
		}
	}
	return held
}

// wantFiles checks that the lease files of server i, read the operator's
// way, record the lease of every client, and returns the snapshot.
func (p *upgradePair) wantFiles(i int) *leasefile.Snapshot {
	p.t.Helper()
	var s *leasefile.Snapshot
	var err error
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if s, err = p.LeaseFiles(i); err == nil {
			break
		}
		var u *leasefile.Unavailable
		if !errors.As(err, &u) || u.Settled || time.Now().After(end) {
			p.t.Fatalf("lease files of server %d: %v", i, err)
		}
	}
	p.wantSnapshot(i, s)
	return s
}

func (p *upgradePair) wantSnapshot(i int, s *leasefile.Snapshot) {
	p.t.Helper()
	if bad := p.snapshotGap(s); bad != "" {
		p.t.Fatalf("the lease files of server %d: %s", i, bad)
	}
}

// snapshotGap says which client's lease a reading of the lease files does
// not record as that client's and current, or "".
func (p *upgradePair) snapshotGap(s *leasefile.Snapshot) string {
	for n, address := range p.truth {
		_, id := clientID(n)
		if l, ok := s.Leases[address]; !ok || l.ClientID != id || l.State != leasefile.StateDefault || int64(l.Expire) <= s.Now {
			return fmt.Sprintf("%+v for the lease %s of client %d (%s), among %d leases in %d rows", l, address, n, id, len(s.Leases), s.Rows)
		}
	}
	return ""
}

// cut keeps pod i from sending anything to its partner, which stops the HA
// connections in both directions and leaves DHCP alone; restore undoes it.
func (p *upgradePair) cut(i int) {
	p.t.Helper()
	p.route(i, "add")
}

func (p *upgradePair) restore(i int) {
	p.t.Helper()
	p.route(i, "del")
}

func (p *upgradePair) route(i int, verb string) {
	p.t.Helper()
	if out, err := p.run("run", "--rm", "--pod", p.podName(i), "--cap-add=NET_ADMIN", "--entrypoint", "ip", p.image,
		"route", verb, "blackhole", p.ip(1-i)+"/32"); err != nil {
		p.t.Fatalf("ip route %s in pod %d: %v\n%s", verb, i, err, out)
	}
}

// freeze stops the Kea process of pod i where it is, and thaw lets it go on.
func (p *upgradePair) freeze(i int) { p.signal(i, "STOP") }
func (p *upgradePair) thaw(i int)   { p.signal(i, "CONT") }

func (p *upgradePair) signal(i int, sig string) {
	p.t.Helper()
	if out, err := p.run("kill", "--signal", sig, p.containerName(i)); err != nil {
		p.t.Fatalf("signal %s to server %d: %v\n%s", sig, i, err, out)
	}
}

// finished checks the upgraded pair: both pods run the current template,
// were replaced in order, and hold every client's lease in memory. With
// before set, no lease was handed out again after that time: the records are
// the ones the legacy pair held.
func (p *upgradePair) finished(before time.Time) {
	p.t.Helper()
	if got := fmt.Sprint(p.replaced); !strings.HasSuffix(got, "1 0]") {
		p.t.Errorf("replaced %v, want pod 1 and then pod 0 last", p.replaced)
	}
	for i := range p.pods {
		if p.pods[i] != p.new {
			p.t.Errorf("pod %d does not run the current template", i)
		}
		held := p.wantRecords(i, "after the upgrade")
		live := 0
		for _, l := range held {
			if l.live() {
				live++
			}
		}
		if live != len(p.truth) {
			p.t.Errorf("server %d holds %d leases for clients, of %d records, and the clients hold %d: %+v", i, live, len(held), len(p.truth), held)
		}
		if before.IsZero() {
			continue
		}
		for n, address := range p.truth {
			if l := held[address]; l.CLTT > before.Unix() {
				p.t.Errorf("server %d has the lease of client %d from %s, after the upgrade began at %s: it is not the lease the legacy pair held",
					i, n, time.Unix(l.CLTT, 0).Format(time.TimeOnly), before.Format(time.TimeOnly))
			}
		}
	}
	// And the clients are given what they had.
	p.obtain(30*time.Second, sortedClients(p.truth)...)
}

func sortedClients(truth map[int]string) []int {
	out := make([]int, 0, len(truth))
	for n := range truth {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// TestLeaseFileInspectionInKeaImage runs the operator's lease file command
// with the shell and tools of the Kea image, over lease files as Kea leaves
// them and as it does not.
func TestLeaseFileInspectionInKeaImage(t *testing.T) {
	k := keaContainerCheck(t)
	image := k.image(t, resources.ComponentDhcp4)
	const header = "address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id\n"
	soon := time.Now().Add(time.Hour).Unix()
	row := func(last int, valid int, expire int64) string {
		return fmt.Sprintf("192.0.2.%d,02:00:00:00:00:%02x,,%d,%d,1,0,0,,0,,0\n", last, last, valid, expire)
	}
	const name = "kea-leases4.csv"
	for title, tc := range map[string]struct {
		files map[string]string
		// want is the leases by last byte of the address, or nil.
		want []int
		// reason is what the reading is refused for.
		reason string
	}{
		"a journal": {
			files: map[string]string{name: header + row(10, 3600, soon) + row(11, 3600, soon) + row(10, 3600, soon+60)},
			want:  []int{10, 11},
		},
		"the result of a cleanup and the journal after it": {
			files: map[string]string{name + ".2": header + row(10, 3600, soon) + row(11, 3600, soon), name: header + row(11, 0, soon) + row(12, 3600, soon)},
			want:  []int{10, 12},
		},
		"a cleanup that finished and has not tidied up": {
			files: map[string]string{name + ".2": header + row(10, 3600, soon), name + ".1": header + row(11, 3600, soon),
				name + ".completed": header + row(11, 3600, soon), name: header + row(12, 3600, soon)},
			want: []int{11, 12},
		},
		"a journal with only its header": {files: map[string]string{name: header}, want: []int{}},
		"a last row that is not finished": {
			files:  map[string]string{name: header + row(10, 3600, soon) + strings.TrimSuffix(row(10, 0, soon), ",0\n")},
			reason: "ends in the middle of a row",
		},
		"a last row without its newline": {
			files:  map[string]string{name: header + row(10, 3600, soon) + strings.TrimSuffix(row(11, 3600, soon), "\n")},
			reason: "ends in the middle of a row",
		},
		"a journal without its header yet": {files: map[string]string{name: ""}, reason: "is empty"},
		"no lease file":                    {files: map[string]string{"other.csv": header}, reason: "no lease file where its configuration says"},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for file, content := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before := time.Now().Unix()
			s, err := leasefile.Read([]byte(`{"Dhcp4": {}}`), func(command []string, _ int) ([]byte, error) {
				args := append([]string{podmanRun, "--rm", "-v", dir + ":" + leasefile.DataDir + ":ro,z", "--entrypoint", command[0], image}, command[1:]...)
				cmd := exec.Command(k.podman, args...)
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("the lease file command failed in the image: %v\n%s", err, stderr.String())
				}
				return out, nil
			})
			if tc.reason != "" {
				var u *leasefile.Unavailable
				if s != nil || !errors.As(err, &u) || u.Settled || !strings.Contains(u.Reason, tc.reason) {
					t.Fatalf("got %+v, %v; want the reading refused, to be read again, because it %q", s, err, tc.reason)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := []int{}
			for last := 0; last < 256; last++ {
				if _, ok := s.Leases[fmt.Sprintf("192.0.2.%d", last)]; ok {
					got = append(got, last)
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) || len(s.Leases) != len(tc.want) {
				t.Errorf("leases %v, want %v", got, tc.want)
			}
			// The clock is the container's, read after the files.
			if after := time.Now().Unix(); s.Now < before || s.Now > after {
				t.Errorf("the clock reading %d is not between %d and %d", s.Now, before, after)
			}
		})
	}
}

// TestHAUpgradeAgainstKea upgrades a pair of real Kea servers that run the
// pod template and configuration v0.0.40 wrote, with leases that real DHCP
// clients obtained, under the rules of internal/harollout and with the
// commands the operator runs in a pod. It runs with KEA_CONFIG_CHECK=1 (see
// keaContainerCheck).
func TestHAUpgradeAgainstKea(t *testing.T) {
	k := keaContainerCheck(t)
	for name, scenario := range map[string]func(*testing.T, keaContainers){
		"healthy pair, operator restarting at every step": upgradeHealthyPair,
		"divergent lease sets with equal counts":          upgradeDivergentLeases,
		"communication lost during the upgrade":           upgradeCommunicationLost,
		"lease file cleanup during inspection":            upgradeCleanupDuringInspection,
		"lease holder restarted before the upgrade":       upgradeLeaseHolderRestarted,
		"persistence disabled":                            upgradePersistenceDisabled,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			scenario(t, k)
		})
	}
}

// The upgrade of a pair in step. The operator is a new process at every
// decision; the partition in the StatefulSet is all that carries over.
func upgradeHealthyPair(t *testing.T, k keaContainers) {
	p := newUpgradePair(t, k, "")
	p.up(upgradeLeases)
	// Three more clients come and go: the journals now have rows for leases
	// that no longer exist, and rows that take them back.
	p.obtain(30*time.Second, 200, 201, 202)
	p.release(200, 201, 202)
	for i := range p.pods {
		s := p.wantFiles(i)
		t.Logf("server %d (v0.0.40 template): %d leases in %d journal rows", i, len(s.Leases), s.Rows)
		if len(s.Leases) != upgradeLeases || s.Rows < upgradeLeases+6 {
			t.Errorf("server %d: %d leases in %d rows, want %d leases and the rows of three more that were released",
				i, len(s.Leases), s.Rows, upgradeLeases)
		}
	}
	began := time.Now()
	time.Sleep(1100 * time.Millisecond)

	p.newRevision()
	// However often the operator starts again, it decides the same, and
	// nothing happens until the StatefulSet controller acts.
	for i := 0; i < 3; i++ {
		plan := p.decide()
		if plan.Partition != 1 || !strings.Contains(plan.Message, fmt.Sprintf("records all %d leases", upgradeLeases)) {
			t.Fatalf("first step, decision %d: partition %d, %s/%s: %s", i, plan.Partition, plan.Phase, plan.Reason, plan.Message)
		}
	}
	p.statefulSet()
	if fmt.Sprint(p.replaced) != "[1]" {
		t.Fatalf("replaced %v after the first step", p.replaced)
	}
	// The replacement joins. Until it is in step and holds the leases, every
	// new operator keeps the last legacy pod.
	var plan harollout.Plan
	for end := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		plan = p.decide()
		if plan.Partition == 0 {
			break
		}
		if plan.Partition != 1 || time.Now().After(end) {
			t.Fatalf("second step: partition %d, %s/%s: %s", plan.Partition, plan.Phase, plan.Reason, plan.Message)
		}
	}
	t.Logf("second step: %s", plan.Message)
	// The replacement started empty and no client has come since: what it
	// holds it fetched from the legacy pod, which therefore held all of it.
	p.wantRecords(1, "after the first step")
	for i := 0; i < 3; i++ {
		if plan = p.decide(); plan.Partition != 0 {
			t.Fatalf("second step, decision %d: partition %d, %s/%s: %s", i, plan.Partition, plan.Phase, plan.Reason, plan.Message)
		}
	}
	reasons := p.roll(3 * time.Minute)
	if strings.Contains(strings.Join(reasons, " "), harollout.ReasonReplacementIsolated) {
		t.Errorf("reasons %v: a replacement that was joining was reported as isolated", reasons)
	}
	if fmt.Sprint(p.replaced) != "[1 0]" {
		t.Errorf("replaced %v, want each pod once", p.replaced)
	}
	p.finished(began)
}

// The two legacy servers lose each other and each hands out one lease the
// other never hears of: as many leases on both, not the same ones. The
// operator keeps both pods.
func upgradeDivergentLeases(t *testing.T, k keaContainers) {
	p := newUpgradePair(t, k, "")
	p.up(6)
	p.cut(0)
	p.cut(1)
	// Each stops waiting for the other and serves every client.
	time.Sleep(2 * haMaxResponseDelay * time.Millisecond)
	p.freeze(1)
	p.obtain(60*time.Second, 100) // only server 0 can have answered
	p.thaw(1)
	p.freeze(0)
	p.obtain(60*time.Second, 101) // only server 1
	p.thaw(0)

	var kept [2]int
	for i := range p.pods {
		s, err := p.LeaseFiles(i)
		if err != nil {
			t.Fatalf("lease files of server %d: %v", i, err)
		}
		kept[i] = s.Kept()
	}
	if kept[0] != 7 || kept[1] != 7 {
		t.Fatalf("the servers hold %d and %d leases, want 7 each for this test to show anything", kept[0], kept[1])
	}

	p.newRevision()
	plan, seen := p.hold(4*haMaxResponseDelay*time.Millisecond, 2)
	t.Logf("as many leases, not the same: %s/%s: %s (reasons %v)", plan.Phase, plan.Reason, plan.Message, seen)
	if plan.Reason != harollout.ReasonLeaseHolderNotConfirmed ||
		!strings.Contains(plan.Message, "no matching record for 1 of the 7 leases") || !strings.Contains(plan.Message, p.truth[101]) {
		t.Errorf("the operator does not name the lease only server 1 holds (%s): %s/%s: %s", p.truth[101], plan.Phase, plan.Reason, plan.Message)
	}
	if len(seen) != 1 || len(p.replaced) != 0 {
		t.Errorf("reasons %v, replaced %v: want one reason and no pod replaced", seen, p.replaced)
	}
}

// The first step is cleared, and then the legacy pod that holds the leases
// and the replacement cannot reach each other. The replacement stops waiting
// and serves alone with an empty lease file. The legacy pod stays until the
// replacement has its leases.
func upgradeCommunicationLost(t *testing.T, k keaContainers) {
	p := newUpgradePair(t, k, "")
	p.up(upgradeLeases)
	began := time.Now()
	time.Sleep(1100 * time.Millisecond)
	p.newRevision()
	if plan := p.decide(); plan.Partition != 1 {
		t.Fatalf("the pair in step did not clear the first pod: %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}
	p.cut(0)
	p.statefulSet()
	// The replacement runs from here on, so the window of hold counts from
	// no earlier than its start.
	if len(p.replaced) != 1 || p.replaced[0] != 1 {
		t.Fatalf("replaced %v before the isolation window, want the first pod", p.replaced)
	}
	replaced := time.Now()
	// The first decision reads the replacement as it first answers, which
	// must be before it stops waiting for its partner.
	state := p.firstAnswer(1, 30*time.Second).Status.Args.HA[0].Servers.Local.State
	t.Logf("the replacement first answered %s after it was created, in HA state %s", time.Since(replaced).Round(100*time.Millisecond), state)
	if !health.HAJoining(state) {
		t.Fatalf("the replacement first answered in HA state %s, which is not one of a server that joins", state)
	}
	plan, seen := p.hold(isolation, 1)
	t.Logf("while cut off, %s after the replacement started: the replacement is in HA state %s, reasons %v",
		time.Since(replaced).Round(100*time.Millisecond), p.state(1), seen)
	if plan.Phase != harollout.Blocked || plan.Reason != harollout.ReasonReplacementIsolated {
		t.Errorf("with the replacement serving alone the operator says %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}
	if !seen[harollout.ReasonReplacementNotJoined] {
		t.Errorf("reasons %v: the operator never reported the replacement as joining", seen)
	}
	if got := len(p.records(1)); got != 0 {
		t.Errorf("the isolated replacement holds %d leases", got)
	}
	p.wantFiles(0)

	p.restore(0)
	// Kea brings the two back together. Whether the replacement fetches the
	// leases on the way is Kea's choice.
	var fetched bool
	for end := time.Now().Add(90 * time.Second); ; time.Sleep(300 * time.Millisecond) {
		plan = p.decide()
		if plan.Partition == 0 {
			fetched = true
			break
		}
		if plan.Reason == harollout.ReasonReplacementMissingLeases {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the pair did not come back: %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
		}
	}
	t.Logf("after the link came back: the replacement is in HA state %s with %d leases (fetched by itself: %t)",
		p.state(1), len(p.records(1)), fetched)
	if !fetched {
		if !strings.Contains(plan.Message, "Delete pod "+p.containerName(1)) {
			t.Errorf("the message does not say which pod to delete: %s", plan.Message)
		}
		p.hold(2*haMaxResponseDelay*time.Millisecond, 1)
		p.wantFiles(0)
		p.replacePod(1, p.update)
	}
	p.roll(3 * time.Minute)
	p.finished(began)
}

// Kea rewrites its lease files every second while clients renew, the files
// are under a name of the user's choosing, and the operator reads them all
// the while. Whatever a reading returns holds every lease; readings that
// caught the cleanup moving files are refused, not misread. The upgrade
// completes under the same load.
func upgradeCleanupDuringInspection(t *testing.T, k keaContainers) {
	const leaseFile = "site-a.csv"
	// cache-threshold 0 has Kea write every renewal down, as it does for a
	// client that renews later in its lease than these do.
	p := newUpgradePair(t, k, `"cache-threshold": 0.0, "lease-database": {"type": "memfile", "name": "`+leaseFile+`", "lfc-interval": 1}`)
	p.up(upgradeLeases)

	// Clients renew for as long as the test runs.
	stop := make(chan struct{})
	var renewals sync.WaitGroup
	var renewed, refused int
	var changed string
	renewals.Add(1)
	go func() {
		defer renewals.Done()
		for n := 0; ; n = (n + 1) % upgradeLeases {
			select {
			case <-stop:
				return
			default:
			}
			option, _ := clientID(n)
			out, _ := p.run(podmanExec, p.clientsName(), "sh", "-c", udhcpc+option+" 2>&1")
			address := ""
			for _, line := range strings.Split(out, "\n") {
				if f := strings.Fields(line); len(f) == 3 && f[0] == "bound" {
					address = f[1]
				}
			}
			switch {
			case address == "":
				refused++
			case address != p.truth[n]:
				changed = fmt.Sprintf("client %d, which holds %s, was given %s", n, p.truth[n], address)
				return
			default:
				renewed++
			}
		}
	}()
	defer func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		renewals.Wait()
	}()

	// Both pods are read as fast as the operator's command runs.
	var ok, unavailable, midCleanup int
	reasons := map[string]int{}
	var readings sync.WaitGroup
	var mu sync.Mutex
	for i := range p.pods {
		config, err := p.runningConfig(i)
		if err != nil {
			t.Fatal(err)
		}
		readings.Add(1)
		go func() {
			defer readings.Done()
			for end := time.Now().Add(30 * time.Second); time.Now().Before(end); {
				s, err := leasefile.Read(config, func(command []string, _ int) ([]byte, error) {
					out, err := p.exec(i, command)
					if err != nil {
						return nil, &leasefile.Unavailable{Reason: err.Error()}
					}
					return out, nil
				})
				var u *leasefile.Unavailable
				mu.Lock()
				switch {
				case err == nil:
					ok++
					if s.Cleanup {
						midCleanup++
					}
					if bad := p.snapshotGap(s); bad != "" {
						t.Errorf("a reading of server %d that was not refused is wrong: %s", i, bad)
					}
				case errors.As(err, &u) && !u.Settled:
					unavailable++
					reasons[u.Reason]++
				default:
					t.Errorf("lease files of server %d: %v", i, err)
				}
				mu.Unlock()
			}
		}()
	}
	readings.Wait()
	t.Logf("readings while Kea cleaned up every second: %d complete (%d of them with a cleanup's files in place), %d refused: %v",
		ok, midCleanup, unavailable, reasons)
	if ok == 0 {
		t.Fatal("no reading succeeded")
	}
	for i := range p.pods {
		out, err := p.exec(i, []string{"ls", leasefile.DataDir})
		if err != nil || !strings.Contains(string(out), leaseFile+".2") || strings.Contains(string(out), "kea-leases4.csv") {
			t.Fatalf("server %d: no result of a cleanup of %s in %s (%v):\n%s", i, leaseFile, leasefile.DataDir, err, out)
		}
	}

	p.newRevision()
	p.roll(4 * time.Minute)
	close(stop)
	renewals.Wait()
	t.Logf("renewals during the test: %d answered, %d unanswered", renewed, refused)
	if changed != "" {
		t.Fatalf("during the upgrade %s: its lease was not kept", changed)
	}
	if renewed == 0 {
		t.Error("no client renewed during the test")
	}
	p.finished(time.Time{})
}

// Kea in the pod that would be left holding the leases restarted (its
// container, not its pod: the lease file is still there). The files of the
// two agree, but nothing in them shows that the restarted process takes part
// in the pair, until a lease handed out after the restart is in both. The
// lease must be dated more than a minute after the restart, because the
// date may come from the other server's clock.
func upgradeLeaseHolderRestarted(t *testing.T, k keaContainers) {
	p := newUpgradePair(t, k, "")
	p.up(upgradeLeases)
	time.Sleep(1100 * time.Millisecond)
	if out, err := p.run("restart", "-t", "1", p.containerName(0)); err != nil {
		t.Fatalf("restarting Kea in pod 0: %v\n%s", err, out)
	}
	time.Sleep(1100 * time.Millisecond)
	p.newRevision()
	plan, seen := p.hold(3*haMaxResponseDelay*time.Millisecond, 2)
	t.Logf("after the restart: %s/%s: %s (reasons %v)", plan.Phase, plan.Reason, plan.Message, seen)
	if plan.Reason != harollout.ReasonLeaseHolderNotConfirmed || !strings.Contains(plan.Message, "last started") {
		t.Errorf("the operator does not say that the lease holder restarted: %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}
	p.wantFiles(0)

	// A client obtains a lease right away. Both servers record it, and it
	// is too soon after the restart to show anything. Under load, the
	// decisions above can take up most of the minute after the restart, so
	// Kea is restarted again for this lease to be obtained well within it.
	before := p.started(0)
	if out, err := p.run("restart", "-t", "1", p.containerName(0)); err != nil {
		t.Fatalf("restarting Kea in pod 0 again: %v\n%s", err, out)
	}
	restarted := p.started(0)
	if !restarted.After(before) {
		t.Fatalf("Kea in pod 0 started at %s and, restarted again, at %s", before.Format(time.TimeOnly), restarted.Format(time.TimeOnly))
	}
	p.obtain(60*time.Second, 300)
	since := time.Since(restarted)
	t.Logf("the first lease after the second restart came %s after it", since.Round(100*time.Millisecond))
	if since > 50*time.Second {
		t.Fatalf("the first lease after the restart took %s; the test needs it within a minute of the restart", since)
	}
	plan, seen = p.hold(3*time.Second, 2)
	t.Logf("a lease %s after the restart: %s", time.Since(restarted).Round(time.Second), plan.Message)
	if len(seen) != 1 || !strings.Contains(plan.Message, "not obtained more than 60 seconds after Kea in "+p.containerName(0)+" last started") {
		t.Errorf("a lease obtained right after the restart: reasons %v, %s", seen, plan.Message)
	}

	// Another one, more than a minute after the restart. Whichever server
	// answers it tells the other.
	time.Sleep(time.Until(restarted.Add(62 * time.Second)))
	p.obtain(60*time.Second, 301)
	var cleared bool
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end) && !cleared; time.Sleep(300 * time.Millisecond) {
		plan = p.decide()
		cleared = plan.Partition == 1
	}
	if !cleared {
		t.Fatalf("after a lease that both servers recorded: %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}
	t.Logf("after a new lease: %s", plan.Message)
	p.roll(3 * time.Minute)
	p.finished(time.Time{})
}

// Servers that write no lease file leave nothing to read: the operator says
// so at once and replaces nothing.
func upgradePersistenceDisabled(t *testing.T, k keaContainers) {
	p := newUpgradePair(t, k, `"lease-database": {"type": "memfile", "persist": false}`)
	p.up(4)
	for i := range p.pods {
		if out, err := p.exec(i, []string{"ls", leasefile.DataDir}); err != nil || strings.TrimSpace(string(out)) != "" {
			t.Fatalf("server %d with persist false has files in %s (%v): %s", i, leasefile.DataDir, err, out)
		}
	}
	p.newRevision()
	plan, seen := p.hold(haMaxResponseDelay*time.Millisecond, 2)
	if plan.Phase != harollout.Blocked || plan.Reason != harollout.ReasonLeaseHolderNotConfirmed || !strings.Contains(plan.Message, "persist is false") {
		t.Errorf("without lease files: %s/%s: %s (reasons %v)", plan.Phase, plan.Reason, plan.Message, seen)
	}
	if len(p.replaced) != 0 {
		t.Errorf("replaced %v", p.replaced)
	}
}

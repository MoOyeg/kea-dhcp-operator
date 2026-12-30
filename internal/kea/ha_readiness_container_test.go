/*
Copyright 2024.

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

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// HA timing of the test pair, in milliseconds. A server that hears nothing
// from its partner for haMaxResponseDelay stops waiting for it.
const (
	haHeartbeatDelay   = 1000
	haMaxResponseDelay = 5000
	haTestLeases       = 25
)

// haStatePartnerDown is the HA state of a server that serves alone.
const haStatePartnerDown = "partner-down"

// haPair is two DHCPv4 servers in load-balancing HA on a podman network of
// their own, each running the configuration the operator renders for its
// ordinal. A server keeps its leases in a memfile inside its container, so
// replacing the container discards them, as replacing a pod with an emptyDir
// does.
type haPair struct {
	t       *testing.T
	podman  string
	image   string
	network string
	prefix  string // first three octets of the network
	id      string
	conf    [2]string // configuration directory per server
	// leaseDir, when set for a server, is mounted where Kea keeps its lease
	// file, so the server starts with the leases the test wrote there.
	leaseDir [2]string
	// tune adjusts the HA settings every configuration of the pair is
	// rendered from.
	tune []func(ha *keav1alpha1.HAConfig)
}

// newHAPair prepares a pair whose HA settings are the test defaults changed
// by tune.
func newHAPair(t *testing.T, k keaContainers, tune ...func(ha *keav1alpha1.HAConfig)) *haPair {
	t.Helper()
	p := &haPair{t: t, podman: k.podman, image: k.image(t, resources.ComponentDhcp4),
		id: fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000), tune: tune}
	p.network = "kea-ha-" + p.id
	// Find a free /24 for the pair.
	var out string
	var err error
	for third := 201 + int(time.Now().UnixNano()%40); third < 255; third++ {
		p.prefix = fmt.Sprintf("10.89.%d", third)
		if out, err = p.run("network", "create", "--subnet", p.prefix+".0/24", p.network); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("creating a podman network: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		for i := range p.conf {
			if t.Failed() {
				logs, _ := p.run("logs", "--tail", "60", p.name(i))
				t.Logf("--- logs of server %d ---\n%s", i, logs)
			}
			_, _ = p.run("rm", "-f", "-t", "1", p.name(i))
		}
		_, _ = p.run("network", "rm", "-f", p.network)
	})

	for i := range p.conf {
		p.conf[i] = t.TempDir()
		p.render(i)
	}
	return p
}

// render writes the configuration the operator renders for server i, with
// the pair's HA settings changed further by change: the configuration of a
// new revision of that server.
func (p *haPair) render(i int, change ...func(ha *keav1alpha1.HAConfig)) {
	p.t.Helper()
	heartbeat, maxResponse, maxAck, unacked := int32(haHeartbeatDelay), int32(haMaxResponseDelay), int32(1000), int32(0)
	ha := &keav1alpha1.HAConfig{
		ThisServerName: p.serverName(i), Mode: testHAModeLB,
		HeartbeatDelay: &heartbeat, MaxResponseDelay: &maxResponse, MaxAckDelay: &maxAck, MaxUnackedClients: &unacked,
		Peers: []keav1alpha1.HAPeer{
			{Name: p.serverName(0), URL: "http://" + p.ip(0) + ":8000/", Role: testRolePrimary},
			{Name: p.serverName(1), URL: "http://" + p.ip(1) + ":8000/", Role: testRoleSecondary},
		},
	}
	for _, f := range append(append([]func(*keav1alpha1.HAConfig){}, p.tune...), change...) {
		f(ha)
	}
	spec := &keav1alpha1.KeaDhcp4ServerSpec{
		InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{"*"}, DHCPSocketType: testDHCPSocketUDP},
		Subnet4: []keav1alpha1.Subnet4{{ID: 1, Subnet: p.prefix + ".0/24",
			Pools: []keav1alpha1.Pool4{{Pool: p.prefix + ".100 - " + p.prefix + ".199"}}}},
		HighAvailability: ha,
	}
	data, err := NewDhcp4ConfigRenderer(spec).RenderJSONWithServerName(p.serverName(i))
	if err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.conf[i], resources.ConfigFileName(resources.ComponentDhcp4)), data, 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func (p *haPair) run(args ...string) (string, error) {
	out, err := exec.Command(p.podman, args...).CombinedOutput()
	return string(out), err
}

func (p *haPair) name(i int) string       { return fmt.Sprintf("kea-ha-%s-%d", p.id, i) }
func (p *haPair) serverName(i int) string { return fmt.Sprintf("ha-%d", i) }
func (p *haPair) ip(i int) string         { return fmt.Sprintf("%s.%d", p.prefix, 10+i) }

// start runs server i in a new container: no leases, as a new pod.
func (p *haPair) start(i int) {
	p.t.Helper()
	cfg := resources.ConfigFileName(resources.ComponentDhcp4)
	args := []string{"run", "-d", "--name", p.name(i), "--network", p.network, "--ip", p.ip(i),
		"--cap-add=NET_RAW", "--cap-add=NET_BIND_SERVICE", "-v", p.conf[i] + ":" + resources.ConfigMountPath + ":ro,z"}
	if p.leaseDir[i] != "" {
		args = append(args, "-v", p.leaseDir[i]+":/var/lib/kea:z")
	}
	args = append(args, "--entrypoint", resources.DefaultCommandForComponent(resources.ComponentDhcp4), p.image,
		"-c", resources.ConfigMountPath+"/"+cfg)
	if out, err := p.run(args...); err != nil {
		p.t.Fatalf("starting server %d: %v\n%s", i, err, out)
	}
}

// replace does what a rolling update does to a pod.
func (p *haPair) replace(i int) {
	p.t.Helper()
	if out, err := p.run("rm", "-f", "-t", "1", p.name(i)); err != nil {
		p.t.Fatalf("removing server %d: %v\n%s", i, err, out)
	}
	p.start(i)
}

// ready runs the readiness probe of an HA pod (or, with ha false, the probe
// without the HA rule) in server i.
func (p *haPair) ready(i int, ha bool) (bool, string) {
	out, err := p.run(append([]string{podmanExec, p.name(i)}, health.ReadinessCommand(resources.ComponentDhcp4, ha)...)...)
	return err == nil, strings.TrimSpace(out)
}

// status is the operator's view of server i: the parsed status-get response.
func (p *haPair) status(i int) (*health.Status, error) {
	out, err := p.run(podmanExec, p.name(i), "sh", "-c",
		strings.Join(quoteAll(health.StatusCommand(health.PortDhcp4)), " ")+" 2>/dev/null")
	if err != nil {
		return nil, fmt.Errorf("status-get: %w: %s", err, out)
	}
	return health.Parse([]byte(out))
}

func (p *haPair) state(i int) string {
	s, err := p.status(i)
	if err != nil || len(s.Args.HA) == 0 {
		return "unknown"
	}
	return s.Args.HA[0].Servers.Local.State
}

func (p *haPair) command(i int, body string) (string, error) {
	return p.run(podmanExec, p.name(i), "wget", "-q", "-O-", "--header", "Content-Type: application/json",
		"--post-data", body, fmt.Sprintf("http://127.0.0.1:%d/", health.PortDhcp4))
}

// addLeases records n leases in server i directly, as if clients had
// obtained them earlier. No client is involved anywhere in these tests, so
// a lease a server holds later can only have come from its partner.
func (p *haPair) addLeases(i, n int) {
	p.t.Helper()
	// One exec for all of them: the loop runs in the container.
	script := fmt.Sprintf(`l=0; while [ $l -lt %d ]; do
wget -q -O- --header 'Content-Type: application/json' --post-data '{"command":"lease4-add","arguments":{"ip-address":"%s.'$((100+l))'","hw-address":"02:00:00:00:00:'$(printf %%02x $l)'","subnet-id":1,"valid-lft":86400}}' http://127.0.0.1:%d/ | grep -q '"result": 0' || exit 1
l=$((l+1)); done`, n, p.prefix, health.PortDhcp4)
	if out, err := p.run(podmanExec, p.name(i), "sh", "-c", script); err != nil {
		p.t.Fatalf("lease4-add on server %d: %v\n%s", i, err, out)
	}
}

// leases returns the addresses server i holds leases for.
func (p *haPair) leases(i int) map[string]bool {
	p.t.Helper()
	out, err := p.command(i, `{"command":"lease4-get-all","arguments":{"subnets":[1]}}`)
	if err != nil {
		p.t.Fatalf("lease4-get-all on server %d: %v\n%s", i, err, out)
	}
	var resp []struct {
		Result    int `json:"result"`
		Arguments struct {
			Leases []struct {
				Address string `json:"ip-address"`
			} `json:"leases"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil || len(resp) != 1 || (resp[0].Result != 0 && resp[0].Result != 3) {
		p.t.Fatalf("lease4-get-all on server %d: %v\n%s", i, err, out)
	}
	held := map[string]bool{}
	for _, l := range resp[0].Arguments.Leases {
		held[l.Address] = true
	}
	return held
}

// waitReady waits for the readiness probe of server i and returns how long
// it took and the failures it printed on the way.
func (p *haPair) waitReady(i int, ha bool, timeout time.Duration) (time.Duration, []string) {
	p.t.Helper()
	start := time.Now()
	var reasons []string
	for {
		ok, out := p.ready(i, ha)
		if ok {
			return time.Since(start), reasons
		}
		if reason, _, _ := strings.Cut(out, ":"); len(reasons) == 0 || reasons[len(reasons)-1] != reason {
			reasons = append(reasons, reason)
		}
		if time.Since(start) > timeout {
			p.t.Fatalf("server %d not ready after %s (HA state %s): %s", i, timeout, p.state(i), out)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// up starts both servers, waits until both serve, and gives each the same n
// leases.
func (p *haPair) up(n int) {
	p.t.Helper()
	p.start(0)
	p.start(1)
	for i := range p.conf {
		p.waitReady(i, true, 60*time.Second)
	}
	for i := range p.conf {
		p.addLeases(i, n)
		if got := len(p.leases(i)); got != n {
			p.t.Fatalf("server %d holds %d leases after adding %d", i, got, n)
		}
	}
}

// servingStates are the HA states a ready server of this pair can be in.
var servingStates = map[string]bool{testHAModeLB: true, haStatePartnerDown: true, "communication-recovery": true}

// TestHAReadinessAgainstKea runs two Kea servers in HA, with the readiness
// probe the operator gives an HA pod, through what a StatefulSet does to
// them: a first start, the loss of a peer, a rolling update, and a rolling
// update whose synchronization fails. The lease checks read the servers'
// lease records; no DHCP client runs, so nothing is renewed. It runs with
// KEA_CONFIG_CHECK=1 (see keaContainerCheck).
func TestHAReadinessAgainstKea(t *testing.T) {
	k := keaContainerCheck(t)
	t.Run("first start", func(t *testing.T) { haFirstStart(t, k) })
	t.Run("start without the partner", func(t *testing.T) { haStartWithoutPartner(t, k) })
	t.Run("partner lost", func(t *testing.T) { haPartnerLost(t, k) })
	t.Run("rolling update", func(t *testing.T) { haRollingUpdate(t, k) })
	t.Run("rolling update without the HA rule (control)", func(t *testing.T) { haRollingUpdateControl(t, k) })
	t.Run("synchronization fails", func(t *testing.T) { haSynchronizationFails(t, k) })
}

// Both peers start together, as when the StatefulSet is created: each
// becomes ready, and only in a state in which it serves.
func haFirstStart(t *testing.T, k keaContainers) {
	p := newHAPair(t, k)
	p.start(0)
	p.start(1)
	for i := range p.conf {
		took, reasons := p.waitReady(i, true, 60*time.Second)
		state := p.state(i)
		t.Logf("server %d ready after %s in %s (not ready before: %v)", i, took.Round(100*time.Millisecond), state, reasons)
		if !servingStates[state] {
			t.Errorf("server %d is ready in HA state %s", i, state)
		}
	}
	for i := range p.conf {
		s, err := p.status(i)
		if err != nil {
			t.Fatal(err)
		}
		if a := health.Assess(s, true, true); !a.Ready {
			t.Errorf("the operator reads server %d as %+v", i, a)
		}
	}
}

// A server that starts without its partner is not ready while it waits
// for it, says so, and becomes ready when Kea lets it serve alone. The
// operator reads the same verdict from the same response.
func haStartWithoutPartner(t *testing.T, k keaContainers) {
	p := newHAPair(t, k)
	p.start(1)
	start := time.Now()
	for {
		if ok, _ := p.ready(1, false); ok {
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatal("Kea did not start")
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Kea answers and its sockets are open: the probe without the HA
	// rule passes now, seconds before the server serves anyone.
	ok, out := p.ready(1, true)
	if ok || !strings.HasPrefix(out, health.ReasonHAJoining+":") {
		t.Fatalf("readiness while waiting for the partner (HA state %s): ready %v, output %q", p.state(1), ok, out)
	}
	if s, err := p.status(1); err != nil {
		t.Fatal(err)
	} else if a := health.Assess(s, true, true); a.Ready || a.Reason != health.ReasonHAJoining {
		t.Errorf("the operator reads the waiting server as %+v", a)
	}
	p.waitReady(1, true, (haMaxResponseDelay+20000)*time.Millisecond)
	if waited := time.Since(start); waited < haMaxResponseDelay*time.Millisecond*8/10 {
		t.Errorf("ready %s after start, before max-response-delay had passed", waited)
	}
	if state := p.state(1); state != haStatePartnerDown {
		t.Errorf("a server alone is ready in HA state %s, want partner-down", state)
	}
}

// Losing the partner never makes the surviving server unready.
func haPartnerLost(t *testing.T, k keaContainers) {
	p := newHAPair(t, k)
	p.up(haTestLeases)
	if out, err := p.run("rm", "-f", "-t", "1", p.name(1)); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	seen := map[string]bool{}
	for end := time.Now().Add(3 * haMaxResponseDelay * time.Millisecond); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		state := p.state(0)
		seen[state] = true
		if ok, out := p.ready(0, true); !ok {
			t.Fatalf("the surviving server became unready in HA state %s: %s", state, out)
		}
	}
	t.Logf("HA states of the surviving server: %v", seen)
	if got := len(p.leases(0)); got != haTestLeases {
		t.Errorf("the surviving server holds %d leases, want %d", got, haTestLeases)
	}
}

// A rolling update replaces the higher ordinal, waits for it to be
// ready, and replaces the other at once. Every lease must be in the new
// peer's records when it reports ready, and in both afterwards.
func haRollingUpdate(t *testing.T, k keaContainers) {
	p := newHAPair(t, k)
	p.up(haTestLeases)
	for _, i := range []int{1, 0} {
		p.replace(i)
		took, reasons := p.waitReady(i, true, 90*time.Second)
		got := len(p.leases(i))
		t.Logf("replaced server %d: ready after %s in %s with %d leases (not ready before: %v)",
			i, took.Round(100*time.Millisecond), p.state(i), got, reasons)
		if got != haTestLeases {
			t.Fatalf("server %d reported ready with %d of %d leases", i, got, haTestLeases)
		}
	}
	for i := range p.conf {
		if got := len(p.leases(i)); got != haTestLeases {
			t.Errorf("after the rolling update server %d holds %d of %d leases", i, got, haTestLeases)
		}
	}
}

// The same rolling update paced by the probe without the HA rule, which
// is what main does today. It is reported, not asserted: how many leases
// survive depends on whether the first heartbeat beats the replacement
// of the other peer.
func haRollingUpdateControl(t *testing.T, k keaContainers) {
	p := newHAPair(t, k)
	p.up(haTestLeases)
	for _, i := range []int{1, 0} {
		p.replace(i)
		took, _ := p.waitReady(i, false, 90*time.Second)
		t.Logf("replaced server %d: probe without the HA rule passed after %s in HA state %s",
			i, took.Round(100*time.Millisecond), p.state(i))
	}
	for i := range p.conf {
		p.waitReady(i, true, 90*time.Second)
	}
	t.Logf("CONTROL: leases after the rolling update: server 0 holds %d, server 1 holds %d, of %d",
		len(p.leases(0)), len(p.leases(1)), haTestLeases)
}

// The new peer cannot fetch the leases although its partner answers
// heartbeats: the partner has no lease commands, so every request for a
// page of leases fails, and Kea repeats the attempt on every heartbeat.
// The new peer must stay unready, so a rollout stops before the peer
// that holds the leases, which keeps them and stays ready.
func haSynchronizationFails(t *testing.T, k keaContainers) {
	p := newHAPair(t, k)
	p.withoutLeaseCommands(0)
	p.seedLeases(0, haTestLeases)
	p.start(0)
	p.waitReady(0, true, 60*time.Second)
	if got := p.assigned(0); got != haTestLeases {
		t.Fatalf("the peer with the lease file holds %d leases, want %d", got, haTestLeases)
	}

	p.start(1)
	seen := map[string]bool{}
	for end := time.Now().Add(3 * haMaxResponseDelay * time.Millisecond); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		seen[p.state(1)] = true
		if ok, _ := p.ready(1, true); ok {
			t.Fatalf("the new peer reported ready in HA state %s with %d of %d leases", p.state(1), len(p.leases(1)), haTestLeases)
		}
		if ok, out := p.ready(0, true); !ok {
			t.Fatalf("the peer that holds the leases became unready: %s", out)
		}
	}
	_, out := p.ready(1, true)
	logs, _ := p.run("logs", p.name(1))
	t.Logf("HA states of the new peer: %v; failed synchronization attempts: %d; its probe says: %s",
		seen, strings.Count(logs, "HA_SYNC_FAILED"), out)
	if !strings.Contains(logs, "HA_SYNC_FAILED") {
		t.Errorf("the new peer never attempted a synchronization that failed")
	}
	if !strings.HasPrefix(out, health.ReasonHAJoining+":") {
		t.Errorf("the new peer's probe output %q does not start with %s:", out, health.ReasonHAJoining)
	}
	if s, err := p.status(1); err != nil {
		t.Error(err)
	} else if a := health.Assess(s, true, true); a.Ready || a.Reason != health.ReasonHAJoining {
		t.Errorf("the operator reads the new peer as %+v", a)
	}
	if got := p.assigned(0); got != haTestLeases {
		t.Errorf("the peer that holds the leases now holds %d of %d", got, haTestLeases)
	}
}

// withoutLeaseCommands removes the lease commands hook from the rendered
// configuration of server i: it still takes part in HA, but cannot hand its
// leases to its partner.
func (p *haPair) withoutLeaseCommands(i int) {
	p.t.Helper()
	path := filepath.Join(p.conf[i], resources.ConfigFileName(resources.ComponentDhcp4))
	data, err := os.ReadFile(path)
	if err != nil {
		p.t.Fatal(err)
	}
	var cfg map[string]map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		p.t.Fatal(err)
	}
	hooks, _ := cfg["Dhcp4"]["hooks-libraries"].([]any)
	var kept []any
	for _, h := range hooks {
		if lib, _ := h.(map[string]any)["library"].(string); !strings.Contains(lib, "lease_cmds") {
			kept = append(kept, h)
		}
	}
	if len(kept) != len(hooks)-1 {
		p.t.Fatalf("expected one lease commands hook among %d hooks", len(hooks))
	}
	cfg["Dhcp4"]["hooks-libraries"] = kept
	if data, err = json.Marshal(cfg); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		p.t.Fatal(err)
	}
}

// seedLeases writes a lease file with n leases for server i to start with.
func (p *haPair) seedLeases(i, n int) {
	p.t.Helper()
	p.leaseDir[i] = p.t.TempDir()
	if err := os.Chmod(p.leaseDir[i], 0o777); err != nil {
		p.t.Fatal(err)
	}
	rows := []string{"address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id"}
	expire := time.Now().Add(24 * time.Hour).Unix()
	for l := 0; l < n; l++ {
		rows = append(rows, fmt.Sprintf("%s.%d,02:00:00:00:00:%02x,,86400,%d,1,0,0,,0,,0", p.prefix, 100+l, l, expire))
	}
	if err := os.WriteFile(filepath.Join(p.leaseDir[i], "kea-leases4.csv"), []byte(strings.Join(rows, "\n")+"\n"), 0o666); err != nil {
		p.t.Fatal(err)
	}
}

// assigned returns how many addresses server i has leased out, from Kea's
// own statistics, which need no lease commands.
func (p *haPair) assigned(i int) int {
	p.t.Helper()
	const stat = "subnet[1].assigned-addresses"
	out, err := p.command(i, `{"command":"statistic-get","arguments":{"name":"`+stat+`"}}`)
	if err != nil {
		p.t.Fatalf("statistic-get on server %d: %v\n%s", i, err, out)
	}
	var resp []struct {
		Arguments map[string][][]any `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil || len(resp) != 1 || len(resp[0].Arguments[stat]) == 0 {
		p.t.Fatalf("statistic-get on server %d: %v\n%s", i, err, out)
	}
	n, _ := resp[0].Arguments[stat][0][0].(float64)
	return int(n)
}

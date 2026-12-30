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
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/harollout"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/leasefile"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// rolloutPair is an haPair whose containers are replaced as a StatefulSet
// replaces pods under the rolling-update partition that harollout.Decide
// returns. It is the Observer Decide reads the servers through, with the
// commands the operator runs in a pod: status-get and the lease count
// script.
type rolloutPair struct {
	*haPair
	// revision each container runs, and the StatefulSet's current and update
	// revisions.
	rev             [2]string
	current, update string
	partition       int
	// config writes the configuration of a revision for server i.
	config map[string]func(i int)
	// settings is the peer-settings annotation of the pods of a revision;
	// empty for pods started before the operator recorded it.
	settings map[string]string
	// replicationOff is what the resource says about lease replication.
	replicationOff string
	// want is the number of leases the pair must never lose.
	want int
	// replaced lists the ordinals replaced, in order, and replacedAt when
	// the container of each replacement started.
	replaced   []int
	replacedAt []time.Time
	revisions  int
}

const firstRevision = "rev-1"

func newRolloutPair(t *testing.T, k keaContainers, tune ...func(ha *keav1alpha1.HAConfig)) *rolloutPair {
	t.Helper()
	p := newHAPair(t, k, tune...)
	r := &rolloutPair{haPair: p, rev: [2]string{firstRevision, firstRevision}, current: firstRevision, update: firstRevision,
		partition: 2, want: haTestLeases, revisions: 1,
		config:   map[string]func(int){firstRevision: func(i int) { p.render(i) }},
		settings: map[string]string{firstRevision: "settings-1"}}
	r.up(r.want)
	r.waitInStep(30 * time.Second)
	return r
}

// waitInStep waits until each server reports the pair's HA mode as its state
// and sees its partner in the same state, in touch: the pair at rest that
// the scenarios start from. Readiness does not wait for that. A server learns
// its partner's state from the next heartbeat, so right after both reach
// the mode one of them can still see the other in the ready state, and the
// operator rightly does not clear a pod then.
func (r *rolloutPair) waitInStep(timeout time.Duration) {
	r.t.Helper()
	inStep := func(i int) bool {
		s, err := r.status(i)
		if err != nil || len(s.Args.HA) == 0 {
			return false
		}
		ha := s.Args.HA[0]
		remote := ha.Servers.Remote
		return ha.Servers.Local.State == ha.Mode && remote != nil && remote.InTouch &&
			!remote.CommunicationInterrupted && remote.LastState == ha.Mode
	}
	start, polls := time.Now(), 0
	for ; !inStep(0) || !inStep(1); time.Sleep(200 * time.Millisecond) {
		polls++
		if time.Since(start) > timeout {
			r.t.Fatalf("the pair is not in step %s after both servers were ready (HA states %s, %s)",
				timeout, r.state(0), r.state(1))
		}
	}
	if polls > 0 {
		r.t.Logf("the pair came in step %s after both servers were ready", time.Since(start).Round(100*time.Millisecond))
	}
}

// newRevision is a new pod template: the StatefulSet controller has seen it
// and the operator stored it with every pod behind the partition. settings
// names its peer settings, config writes its configuration.
func (r *rolloutPair) newRevision(settings string, config func(i int)) {
	r.revisions++
	r.update = fmt.Sprintf("rev-%d", r.revisions)
	r.config[r.update], r.settings[r.update] = config, settings
	r.partition = 2
}

func (r *rolloutPair) Observe(i int) harollout.Observation {
	if out, err := r.run("inspect", "-f", "{{.State.Running}}", r.name(i)); err != nil || strings.TrimSpace(out) != "true" {
		return harollout.Observation{NotRunning: containerNotRunning}
	}
	s, err := r.status(i)
	if err != nil {
		return harollout.Observation{NoAnswer: true}
	}
	return harollout.Observation{Status: s}
}

// LeaseFiles is for pods of an earlier release, which this pair never has.
func (r *rolloutPair) LeaseFiles(int) (*leasefile.Snapshot, error) {
	return nil, &leasefile.Unavailable{Reason: "every server of this pair can be asked"}
}

// Leases runs the operator's lease count script in the container.
func (r *rolloutPair) Leases(i int) (int, error) {
	cmd := exec.Command(r.podman, append([]string{podmanExec, r.name(i)}, health.LeaseCountCommand()...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return health.ParseLeaseCount(out)
}

// decide is the operator's part of a reconcile: it stores the partition
// Decide returns.
func (r *rolloutPair) decide() harollout.Plan {
	in := harollout.Input{Observed: true, Settled: r.current == r.update, Partition: r.partition,
		PeerSettings: r.settings[r.update], ReplicationOff: r.replicationOff}
	for i, rev := range r.rev {
		in.Pods = append(in.Pods, harollout.Pod{Name: r.name(i), Present: true, AtTarget: rev == r.update,
			Baseline: rev == r.current, Active: true, PeerSettings: r.settings[rev]})
	}
	plan := harollout.Decide(in, r)
	r.partition = plan.Partition
	return plan
}

// statefulSet is one pass of the StatefulSet controller: from the highest
// ordinal down to the partition it replaces the first pod that does not run
// the update revision and stops at a pod that is not ready. Before a pod is
// removed the test checks what the rollout exists for: the other pod holds
// every lease.
func (r *rolloutPair) statefulSet() {
	r.t.Helper()
	for i := len(r.rev) - 1; i >= r.partition; i-- {
		if r.rev[i] != r.update {
			if held := len(r.leases(1 - i)); held != r.want {
				r.t.Fatalf("server %d is being replaced while server %d holds %d of %d leases (HA state %s)",
					i, 1-i, held, r.want, r.state(1-i))
			}
			r.recreate(i)
			return
		}
		if ok, _ := r.ready(i, true); !ok {
			return
		}
	}
	for i := range r.rev {
		if ok, _ := r.ready(i, true); !ok || r.rev[i] != r.update {
			return
		}
	}
	r.current = r.update
}

// recreate replaces the container of ordinal i by one of the revision the
// StatefulSet controller creates a pod from at that ordinal.
func (r *rolloutPair) recreate(i int) {
	r.t.Helper()
	rev := r.current
	if i >= r.partition {
		rev = r.update
	}
	r.config[rev](i)
	r.replace(i)
	r.rev[i] = rev
	r.replaced = append(r.replaced, i)
	r.replacedAt = append(r.replacedAt, time.Now())
}

// roll reconciles and lets the StatefulSet controller act until the rollout
// is over, and returns the reasons the operator gave on the way.
func (r *rolloutPair) roll(timeout time.Duration) []string {
	r.t.Helper()
	var reasons []string
	last := ""
	for end := time.Now().Add(timeout); ; time.Sleep(300 * time.Millisecond) {
		plan := r.decide()
		if line := fmt.Sprintf("partition %d, %s/%s: %s", plan.Partition, plan.Phase, plan.Reason, plan.Message); line != last {
			r.t.Log(line)
			last = line
			reasons = append(reasons, plan.Reason)
		}
		if plan.Phase == harollout.Idle {
			return reasons
		}
		if time.Now().After(end) {
			r.t.Fatalf("the rollout did not complete in %s: %s (HA states %s, %s)", timeout, last, r.state(0), r.state(1))
		}
		r.statefulSet()
	}
}

// hold reconciles for d and fails when the partition leaves want. It
// returns every reason seen and the plan of the first reconcile that began
// once d had passed, so what the caller checks is what the operator decides
// after the whole window, not just before its end. A window that counts
// from a replacement uses holdReplacement.
func (r *rolloutPair) hold(d time.Duration, want int) (harollout.Plan, map[string]bool) {
	r.t.Helper()
	seen := map[string]bool{}
	end := time.Now().Add(d)
	for {
		at := time.Now()
		plan := r.decide()
		seen[plan.Reason] = true
		if plan.Partition != want {
			r.t.Fatalf("partition %d, want it held at %d: %s/%s: %s (HA states %s, %s)",
				plan.Partition, want, plan.Phase, plan.Reason, plan.Message, r.state(0), r.state(1))
		}
		if !at.Before(end) {
			return plan, seen
		}
		r.statefulSet()
		time.Sleep(300 * time.Millisecond)
	}
}

// replacementStart bounds the time from the start of holdReplacement to the
// start of the replacement it watches.
const replacementStart = time.Minute

// holdReplacement is hold with its window counted from the start of the
// container of the nth replacement, not from the call. A server's wait for
// its partner starts with its container; on a loaded host a reconcile takes
// seconds, and a window counted from the call can end before the replacement
// has stopped waiting. The nth replacement must start within
// replacementStart of the call. The partition must stay at want from the
// call on, and the plan returned comes from a reconcile that began d or more
// after the replacement started.
func (r *rolloutPair) holdReplacement(nth int, d time.Duration, want int) (harollout.Plan, map[string]bool) {
	r.t.Helper()
	seen := map[string]bool{}
	begin := time.Now()
	deadline := begin.Add(replacementStart)
	for {
		at := time.Now()
		plan := r.decide()
		seen[plan.Reason] = true
		if plan.Partition != want {
			r.t.Fatalf("partition %d, want it held at %d: %s/%s: %s (HA states %s, %s)",
				plan.Partition, want, plan.Phase, plan.Reason, plan.Message, r.state(0), r.state(1))
		}
		if len(r.replacedAt) >= nth {
			if started := r.replacedAt[nth-1]; at.Sub(started) >= d {
				r.t.Logf("held %s from the start of replacement %d (%s from the call)",
					at.Sub(started).Round(100*time.Millisecond), nth, at.Sub(begin).Round(100*time.Millisecond))
				return plan, seen
			}
		} else if at.After(deadline) {
			r.t.Fatalf("replacement %d did not start within %s: partition %d, %s/%s: %s",
				nth, replacementStart, plan.Partition, plan.Phase, plan.Reason, plan.Message)
		}
		r.statefulSet()
		time.Sleep(300 * time.Millisecond)
	}
}

// wantLeases checks the leases of both servers with lease4-get-all, and that
// the operator's script counts the same.
func (r *rolloutPair) wantLeases(want ...int) {
	r.t.Helper()
	for i, n := range want {
		held := len(r.leases(i))
		if held != n {
			r.t.Errorf("server %d holds %d leases, want %d", i, held, n)
		}
		if counted, err := r.Leases(i); err != nil || counted != held {
			r.t.Errorf("the lease count script says %d (%v) on server %d, which holds %d", counted, err, i, held)
		}
	}
}

// cut takes server i off the pair's network, and restore puts it back with
// the same address.
func (r *rolloutPair) cut(i int) {
	r.t.Helper()
	if out, err := r.run("network", "disconnect", r.network, r.name(i)); err != nil {
		r.t.Fatalf("disconnecting server %d: %v\n%s", i, err, out)
	}
}

func (r *rolloutPair) restore(i int) {
	r.t.Helper()
	if out, err := r.run("network", "connect", "--ip", r.ip(i), r.network, r.name(i)); err != nil {
		r.t.Fatalf("reconnecting server %d: %v\n%s", i, err, out)
	}
}

// isolation, counted from the start of a replacement, is long enough for it
// to stop waiting for a partner it cannot reach and serve alone, with time
// left to watch what the operator does then.
const isolation = 4 * haMaxResponseDelay * time.Millisecond

// TestHARolloutAgainstKea steps rolling updates of two real Kea servers with
// the rules of internal/harollout, reading them with the commands the
// operator runs in a pod. Whenever a server is replaced the test first
// checks that the other one holds every lease. It runs with
// KEA_CONFIG_CHECK=1 (see keaContainerCheck).
func TestHARolloutAgainstKea(t *testing.T) {
	k := keaContainerCheck(t)
	for name, scenario := range map[string]func(*testing.T, keaContainers){
		"hot standby":                           rolloutHotStandby,
		"communication lost during the rollout": rolloutCommunicationLost,
		"HA listener port changed":              rolloutListenerChanged,
		"TLS turned on":                         rolloutTLSTurnedOn,
		"synchronization disabled":              rolloutSyncDisabled,
		"more leases than one page":             rolloutLeaseCountPages,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			scenario(t, k)
		})
	}
}

// A hot-standby pair, whose two servers both report the state hot-standby:
// the standby is replaced, then the primary, and nothing is lost.
func rolloutHotStandby(t *testing.T, k keaContainers) {
	r := newRolloutPair(t, k, func(ha *keav1alpha1.HAConfig) {
		ha.Mode = testHAModeHotStandby
		ha.Peers[1].Role = testRoleStandby
	})
	for i := range r.rev {
		if state := r.state(i); state != testHAModeHotStandby {
			t.Fatalf("server %d of the pair at rest is in HA state %s", i, state)
		}
	}
	r.newRevision(r.settings[firstRevision], func(i int) { r.render(i) })
	reasons := r.roll(3 * time.Minute)
	if fmt.Sprint(r.replaced) != "[1 0]" {
		t.Errorf("replaced %v, want the standby and then the primary", r.replaced)
	}
	// A joining replacement is in step within milliseconds of its first
	// heartbeat here, so the operator may or may not have caught it joining.
	// It must never have called it isolated.
	if strings.Contains(strings.Join(reasons, " "), harollout.ReasonReplacementIsolated) {
		t.Errorf("reasons %v: a replacement that was joining was reported as isolated", reasons)
	}
	r.wantLeases(r.want, r.want)
}

// The server that holds the leases loses the network while its partner is
// being replaced. The replacement stops waiting and serves alone with an
// empty lease file. The lease holder stays; when the network is back the
// rollout goes on only once the replacement holds the leases.
func rolloutCommunicationLost(t *testing.T, k keaContainers) {
	r := newRolloutPair(t, k)
	r.newRevision(r.settings[firstRevision], func(i int) { r.render(i) })
	if plan := r.decide(); plan.Partition != 1 {
		t.Fatalf("the pair in step did not clear the first pod: %+v", plan)
	}
	r.cut(0)
	r.statefulSet()
	plan, seen := r.holdReplacement(1, isolation, 1)
	t.Logf("while cut off: HA states %s and %s, reasons %v", r.state(0), r.state(1), seen)
	if plan.Phase != harollout.Blocked || plan.Reason != harollout.ReasonReplacementIsolated {
		t.Errorf("with the replacement serving alone the operator says %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}
	if !seen[harollout.ReasonReplacementNotJoined] {
		t.Errorf("reasons %v: the operator never reported the replacement as joining", seen)
	}
	if state := r.state(1); state != haStatePartnerDown {
		t.Errorf("the isolated replacement is in HA state %s, want partner-down", state)
	}
	r.wantLeases(r.want, 0)

	r.restore(0)
	// Kea brings the two back to the normal state. Whether the replacement
	// fetches the leases on the way is Kea's choice: it only does when its
	// partner reports updates it could not send.
	var fetched bool
	for end := time.Now().Add(90 * time.Second); ; time.Sleep(300 * time.Millisecond) {
		plan = r.decide()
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
	t.Logf("after the network came back: HA states %s and %s, the replacement holds %d leases (fetched by itself: %t)",
		r.state(0), r.state(1), len(r.leases(1)), fetched)
	if !fetched {
		// It serves next to its partner with none of the leases. The operator
		// says what to do, and keeps the lease holder until it is done.
		if !strings.Contains(plan.Message, "Delete pod "+r.name(1)) {
			t.Errorf("the message does not say which pod to delete: %s", plan.Message)
		}
		r.hold(2*haMaxResponseDelay*time.Millisecond, 1)
		r.wantLeases(r.want, 0)
		r.recreate(1)
	}
	r.roll(3 * time.Minute)
	if last := r.replaced[len(r.replaced)-1]; last != 0 {
		t.Errorf("replaced %v, want the lease holder last", r.replaced)
	}
	r.wantLeases(r.want, r.want)
}

// The new pod template moves the HA listener to another port, so old and new
// servers cannot reach each other. The settings are refused before any pod
// is replaced. A pair whose pods do not record their settings gets as far as
// the first pod: the replacement serves alone, and the lease holder stays.
// Withdrawing the change replaces the isolated pod again and completes.
func rolloutListenerChanged(t *testing.T, k keaContainers) {
	r := newRolloutPair(t, k)
	moved := func(ha *keav1alpha1.HAConfig) {
		for i := range ha.Peers {
			ha.Peers[i].URL = strings.Replace(ha.Peers[i].URL, ":8000/", ":8001/", 1)
		}
	}
	r.newRevision("settings-2", func(i int) { r.render(i, moved) })
	plan, _ := r.hold(2*time.Second, 2)
	if plan.Phase != harollout.Blocked || plan.Reason != harollout.ReasonPeerSettingsChanged {
		t.Fatalf("changed peer settings: %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}
	if len(r.replaced) != 0 {
		t.Fatalf("replaced %v although the settings were refused", r.replaced)
	}

	// Pods of an operator that did not record the settings yet.
	r.settings = map[string]string{}
	if plan = r.decide(); plan.Partition != 1 {
		t.Fatalf("the pair in step did not clear the first pod: %+v", plan)
	}
	plan, seen := r.holdReplacement(1, isolation, 1)
	t.Logf("old and new listener: HA states %s and %s, reasons %v", r.state(0), r.state(1), seen)
	if plan.Phase != harollout.Blocked || plan.Reason != harollout.ReasonReplacementIsolated {
		t.Errorf("with the replacement on another port the operator says %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}
	r.wantLeases(r.want, 0)

	r.newRevision("", func(i int) { r.render(i) })
	if reasons := r.roll(3 * time.Minute); strings.Contains(strings.Join(reasons, " "), harollout.ReasonReplacementIsolated) {
		t.Errorf("reasons %v: the corrected replacement was reported as isolated while it joined", reasons)
	}
	if fmt.Sprint(r.replaced) != "[1 1 0]" {
		t.Errorf("replaced %v, want the isolated pod again and then the lease holder", r.replaced)
	}
	r.wantLeases(r.want, r.want)
}

// The new pod template turns TLS on for the HA peers. A server with TLS and
// one without cannot synchronize: refused up front, and when not known up
// front, stopped at the first pod.
func rolloutTLSTurnedOn(t *testing.T, k keaContainers) {
	r := newRolloutPair(t, k)
	r.newRevision("settings-tls", func(i int) {
		r.render(i)
		r.withHATLS(i)
	})
	plan, _ := r.hold(2*time.Second, 2)
	if plan.Phase != harollout.Blocked || plan.Reason != harollout.ReasonPeerSettingsChanged {
		t.Fatalf("changed peer settings: %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}

	r.settings = map[string]string{}
	if plan = r.decide(); plan.Partition != 1 {
		t.Fatalf("the pair in step did not clear the first pod: %+v", plan)
	}
	plan, seen := r.holdReplacement(1, isolation, 1)
	logs, _ := r.run("logs", "--tail", "400", r.name(1))
	t.Logf("TLS on one side: HA states %s and %s, reasons %v, last plan %s/%s: %s",
		r.state(0), r.state(1), seen, plan.Phase, plan.Reason, plan.Message)
	if o := r.Observe(1); o.NotRunning != "" {
		t.Fatalf("the server with TLS did not start, so the test shows nothing about TLS:\n%s", logs)
	}
	if plan.Reason != harollout.ReasonReplacementIsolated {
		t.Errorf("with TLS on the replacement only the operator says %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}
	if fmt.Sprint(r.replaced) != "[1]" {
		t.Errorf("replaced %v, want only the first pod", r.replaced)
	}
	r.wantLeases(r.want, 0)
}

// With sync-leases off a new server serves next to its partner within
// seconds and holds nothing. The setting is refused before a pod is
// replaced. Where the resource does not say so, the lease count keeps the
// lease holder in place although both servers report the normal state.
func rolloutSyncDisabled(t *testing.T, k keaContainers) {
	off := false
	r := newRolloutPair(t, k, func(ha *keav1alpha1.HAConfig) { ha.SyncLeases = &off })
	r.newRevision(r.settings[firstRevision], func(i int) { r.render(i) })
	r.replicationOff = "sync-leases is false"
	plan, _ := r.hold(2*time.Second, 2)
	if plan.Phase != harollout.Blocked || plan.Reason != harollout.ReasonReplicationDisabled {
		t.Fatalf("sync-leases off: %s/%s: %s", plan.Phase, plan.Reason, plan.Message)
	}

	r.replicationOff = ""
	if plan = r.decide(); plan.Partition != 1 {
		t.Fatalf("the pair in step did not clear the first pod: %+v", plan)
	}
	r.statefulSet()
	start := time.Now()
	for r.state(1) != testHAModeLB {
		if time.Since(start) > time.Minute {
			t.Fatalf("the replacement is in HA state %s", r.state(1))
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Logf("the replacement reached load-balancing %s after its start with %d leases",
		time.Since(start).Round(100*time.Millisecond), len(r.leases(1)))
	plan, seen := r.hold(isolation, 1)
	if plan.Reason != harollout.ReasonReplacementMissingLeases || !strings.Contains(plan.Message, "holds 0 leases") {
		t.Errorf("replacement in step without leases: %s/%s: %s (reasons %v)", plan.Phase, plan.Reason, plan.Message, seen)
	}
	if ok, _ := r.ready(1, true); !ok {
		t.Error("the replacement is not ready: this scenario is about a pod whose readiness says nothing")
	}
	r.wantLeases(r.want, 0)
}

// The lease count script against a server with more leases than fit in one
// page: exactly two pages, and one lease more.
func rolloutLeaseCountPages(t *testing.T, k keaContainers) {
	const pages = 2
	p := newHAPair(t, k)
	r := &rolloutPair{haPair: p}
	rows := []string{"address,hwaddr,client_id,valid_lifetime,expire,subnet_id,fqdn_fwd,fqdn_rev,hostname,state,user_context,pool_id"}
	expire := time.Now().Add(24 * time.Hour).Unix()
	const n = pages * 2000
	for l := 0; l < n; l++ {
		rows = append(rows, fmt.Sprintf("198.18.%d.%d,02:00:00:00:%02x:%02x,,86400,%d,1,0,0,,0,,0", l/250, l%250+1, l/250, l%250, expire))
	}
	p.leaseDir[0] = t.TempDir()
	if err := os.Chmod(p.leaseDir[0], 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.leaseDir[0], "kea-leases4.csv"), []byte(strings.Join(rows, "\n")+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	p.start(0)
	p.waitReady(0, false, 60*time.Second)
	if got, err := r.Leases(0); err != nil || got != n {
		t.Fatalf("the script counts %d leases (%v), want %d", got, err, n)
	}
	p.addLeases(0, 1)
	if got, err := r.Leases(0); err != nil || got != n+1 {
		t.Fatalf("the script counts %d leases (%v), want %d", got, err, n+1)
	}
}

// withHATLS turns TLS on in the rendered configuration of server i: a
// certificate for both servers, the HA listener and the peers on https.
func (p *haPair) withHATLS(i int) {
	p.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		p.t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kea-ha-test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses: []net.IP{net.ParseIP(p.ip(0)), net.ParseIP(p.ip(1))}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		p.t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		p.t.Fatal(err)
	}
	for name, block := range map[string]*pem.Block{
		"ha-cert.pem": {Type: "CERTIFICATE", Bytes: der},
		"ha-key.pem":  {Type: "PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(filepath.Join(p.conf[i], name), pem.EncodeToMemory(block), 0o644); err != nil {
			p.t.Fatal(err)
		}
	}

	path := filepath.Join(p.conf[i], resources.ConfigFileName(resources.ComponentDhcp4))
	data, err := os.ReadFile(path)
	if err != nil {
		p.t.Fatal(err)
	}
	var cfg map[string]map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		p.t.Fatal(err)
	}
	found := false
	hooks, _ := cfg["Dhcp4"]["hooks-libraries"].([]any)
	for _, h := range hooks {
		params, _ := h.(map[string]any)["parameters"].(map[string]any)
		relationships, _ := params["high-availability"].([]any)
		for _, rel := range relationships {
			ha := rel.(map[string]any)
			ha["trust-anchor"] = resources.ConfigMountPath + "/ha-cert.pem"
			ha["cert-file"] = resources.ConfigMountPath + "/ha-cert.pem"
			ha["key-file"] = resources.ConfigMountPath + "/ha-key.pem"
			peers, _ := ha["peers"].([]any)
			for _, peer := range peers {
				m := peer.(map[string]any)
				m["url"] = strings.Replace(m["url"].(string), "http://", "https://", 1)
			}
			found = true
		}
	}
	if !found {
		p.t.Fatal("no high-availability settings in the rendered configuration")
	}
	if data, err = json.Marshal(cfg); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		p.t.Fatal(err)
	}
}

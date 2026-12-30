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

package harollout

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/leasefile"
)

const (
	lb         = "load-balancing"
	hotStandby = "hot-standby"
	down       = health.HAStatePartnerDown
	waiting    = "waiting"
	syncing    = "syncing"
	// haReady is Kea's HA state "ready": the server has its partner's
	// leases and does not serve yet.
	haReady     = "ready"
	unavailable = "unavailable"

	// What the operator found instead of an answer, and what a resource
	// says about lease replication.
	execRefused = "exec refused"
	crashLoop   = "CrashLoopBackOff"
	exited      = "Error"
	syncOff     = "sync-leases is false"
)

// kea is a status-get response of a server in mode, in HA state local,
// whose last word from its partner was state remote. With interrupted the
// server has lost its partner; remote "" means it never heard from it.
func kea(mode, local, remote string, interrupted bool) Observation {
	body := fmt.Sprintf(`[ { "arguments": { "dhcp-state": { "disabled-by-db-connection": [  ], "disabled-by-user": false }, `+
		`"high-availability": [ { "ha-mode": %q, "ha-servers": { "local": { "role": "primary", "server-name": "a", "state": %q }, `+
		`"remote": { "age": 1, "communication-interrupted": %t, "in-touch": %t, "last-state": %q, "role": "secondary", "server-name": "b" } } } ], `+
		`"sockets": { "status": "ready" } }, "result": 0 } ]`, mode, local, interrupted, remote != "", remote)
	s, err := health.Parse([]byte(body))
	if err != nil {
		panic(err)
	}
	return Observation{Status: s}
}

// together is a server serving with its partner in the pair's normal state.
func together(mode string) Observation { return kea(mode, mode, mode, false) }

// alone is a server serving without its partner.
func alone() Observation { return kea(lb, down, unavailable, true) }

func disabledByUser() Observation {
	o := together(lb)
	o.Status.Args.DHCPState.DisabledByUser = true
	return o
}

// pair scripts the two servers and counts what Decide asked.
type pair struct {
	obs      map[int]Observation
	leases   map[int]int
	leaseErr map[int]error
	asked    int
	// files are the servers' lease files, fileErr why they could not be
	// read, and read the ordinals whose files were read, in order.
	files   map[int]*leasefile.Snapshot
	fileErr map[int]error
	read    []int
}

func (p *pair) LeaseFiles(i int) (*leasefile.Snapshot, error) {
	p.asked++
	p.read = append(p.read, i)
	return p.files[i], p.fileErr[i]
}

func (p *pair) Observe(i int) Observation { p.asked++; return p.obs[i] }

func (p *pair) Leases(i int) (int, error) {
	p.asked++
	return p.leases[i], p.leaseErr[i]
}

// Pod kinds. A pod that is neither old nor current runs the revision of a
// rollout that never completed and that is no longer the target.
var (
	old     = Pod{Present: true, Active: true, Baseline: true}
	current = Pod{Present: true, Active: true, AtTarget: true}
	stray   = Pod{Present: true, Active: true}
)

func pods(kinds ...Pod) []Pod {
	out := make([]Pod, len(kinds))
	for i, k := range kinds {
		k.Name = fmt.Sprintf("dhcp-%d", i)
		out[i] = k
	}
	return out
}

func TestDecide(t *testing.T) {
	settled := Pod{Present: true, Active: true, AtTarget: true, Baseline: true}
	backup := Pod{Present: true}
	withSettings := func(p Pod, s string) Pod { p.PeerSettings = s; return p }
	missing := Pod{Active: true}

	cases := []struct {
		name string
		in   Input
		pair pair
		// want
		partition int
		phase     Phase
		reason    string
		says      string
		// silent: decided without asking the servers anything.
		silent bool
	}{
		// Nothing to do, and no reason to ask the servers.
		{name: "at rest", in: Input{Pods: pods(settled, settled), Observed: true, Settled: true, Partition: 2},
			partition: 2, phase: Idle, reason: ReasonNoRollout, silent: true},
		{name: "at rest, protection waived earlier", in: Input{Pods: pods(settled, settled), Observed: true, Settled: true, Waived: true},
			partition: 2, phase: Idle, reason: ReasonNoRollout, silent: true},

		// A new template never arrives with a pod already cleared, whatever
		// the partition was: the status describes the previous template.
		{name: "new template at rest", in: Input{Pods: pods(settled, settled), Changing: true, Observed: true, Settled: true, Partition: 2},
			partition: 2, phase: Progressing, silent: true},
		{name: "new template while the last pod of a rollout joins", in: Input{Pods: pods(current, current), Changing: true, Observed: true, Partition: 0},
			partition: 2, phase: Progressing, silent: true},
		{name: "new template, protection waived for it", in: Input{Pods: pods(settled, settled), Changing: true, Observed: true, Settled: true, Waived: true},
			partition: 2, phase: Progressing, silent: true},
		{name: "status not caught up", in: Input{Pods: pods(old, old), Observed: false, Partition: 2},
			partition: 2, phase: Progressing, silent: true},
		{name: "status not caught up mid-rollout", in: Input{Pods: pods(old, current), Observed: false, Partition: 1},
			partition: 1, phase: Progressing, silent: true},
		{name: "pod being recreated", in: Input{Pods: pods(old, missing), Observed: true, Partition: 1},
			partition: 1, phase: Progressing, says: "dhcp-1", silent: true},

		// First step: the higher ordinal goes when the lower one holds the leases.
		{name: "pair in step", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}, leases: map[int]int{0: 25, 1: 25}},
			partition: 1, phase: Progressing, says: "Replacing dhcp-1"},
		{name: "hot standby pair in step", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: together(hotStandby), 1: together(hotStandby)}, leases: map[int]int{0: 25, 1: 25}},
			partition: 1, phase: Progressing},
		{name: "no leases at all", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}},
			partition: 1, phase: Progressing},
		{name: "the pod to be left has fewer leases", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}, leases: map[int]int{0: 3, 1: 25}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed, says: "holds 3 while dhcp-1 holds 25"},
		{name: "the pod to be left is itself joining", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: kea(lb, syncing, down, false), 1: alone()}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed, says: "dhcp-0, which would be left holding the leases, is in HA state syncing"},
		{name: "the pod to be left has its service disabled", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: disabledByUser(), 1: together(lb)}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed, says: "does not serve"},
		{name: "the pod to be left cannot be asked", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: {Err: execRefused}, 1: together(lb)}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed, says: execRefused},
		{name: "both serve without the other", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: alone()}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed, says: "Nothing shows that they hold the same leases"},
		{name: "communication recovery", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: kea(lb, haStateCommunicationRecovery, lb, true), 1: kea(lb, haStateCommunicationRecovery, lb, true)}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed},
		{name: "one side has lost the other", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: kea(lb, lb, lb, true)}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed},
		{name: "leases cannot be counted", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair: pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}, leases: map[int]int{1: 25},
				leaseErr: map[int]error{0: errors.New("no answer to lease4-get-page")}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed, says: "could not be counted"},

		// A pod in which Kea does not serve holds nothing its partner lacks.
		{name: "broken pod, partner serves alone", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: {NotRunning: crashLoop}}},
			partition: 1, phase: Progressing, says: crashLoop},
		{name: "deaf pod, partner serves alone", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: {NoAnswer: true}}},
			partition: 1, phase: Progressing},
		{name: "joining pod, partner serves alone", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: kea(lb, waiting, down, false)}},
			partition: 1, phase: Progressing},
		{name: "pod that cannot be asked is not taken for silent", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: {Err: "exec timed out"}}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed},
		{name: "broken pod, and the other is not serving either", in: Input{Pods: pods(old, old), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: kea(lb, waiting, "", false), 1: {NotRunning: crashLoop}}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed},

		// Second step: the replacement must have joined and hold the leases.
		{name: "replacement not started", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: {NotRunning: "ContainerCreating"}}},
			partition: 1, phase: Waiting, reason: ReasonReplacementNotJoined, says: "ContainerCreating"},
		{name: "replacement waiting", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: kea(lb, waiting, "", false)}},
			partition: 1, phase: Waiting, reason: ReasonReplacementNotJoined},
		{name: "replacement syncing", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: kea(lb, syncing, down, false)}},
			partition: 1, phase: Waiting, reason: ReasonReplacementNotJoined},
		{name: "replacement has the leases and waits for its partner", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: kea(lb, haReady, down, false)}},
			partition: 1, phase: Waiting, reason: ReasonReplacementNotJoined},
		{name: "replacement cannot be asked", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: {Err: execRefused}}},
			partition: 1, phase: Waiting, reason: ReasonReplacementNotJoined},
		{name: "replacement serves alone while the old pod serves", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: alone()}},
			partition: 1, phase: Blocked, reason: ReasonReplacementIsolated, says: "empty lease database"},
		{name: "replacement serves alone, old pod has not noticed yet", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: alone()}},
			partition: 1, phase: Blocked, reason: ReasonReplacementIsolated},
		// Seen with real servers for a heartbeat after the replacement joined:
		// it serves with its partner, whose view of it is still the old one.
		{name: "replacement in step, old pod still sees it joining", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: kea(lb, lb, haReady, false), 1: together(lb)}},
			partition: 1, phase: Waiting, reason: ReasonReplacementNotJoined, says: "sees its partner in state ready"},
		{name: "replacement in step, old pod still sees it waiting", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: kea(lb, lb, waiting, false), 1: together(lb)}},
			partition: 1, phase: Waiting, reason: ReasonReplacementNotJoined},
		{name: "replacement in the normal state without communication", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: kea(lb, lb, lb, true)}},
			partition: 1, phase: Blocked, reason: ReasonReplacementIsolated},
		{name: "replacement serves alone, old pod gone", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: {NotRunning: exited}, 1: alone()}},
			partition: 1, phase: Waiting, reason: ReasonReplacementNotJoined},
		{name: "replacement in step without the leases", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}, leases: map[int]int{0: 25, 1: 0}},
			partition: 1, phase: Waiting, reason: ReasonReplacementMissingLeases, says: "Delete pod dhcp-1"},
		{name: "replacement in step, leases cannot be counted", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair: pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}, leases: map[int]int{0: 25},
				leaseErr: map[int]error{1: errors.New("no answer")}},
			partition: 1, phase: Waiting, reason: ReasonReplacementNotJoined},
		{name: "replacement joined with the leases", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}, leases: map[int]int{0: 25, 1: 25}},
			partition: 0, phase: Progressing, says: "Replacing dhcp-0"},
		{name: "hot standby replacement joined", in: Input{Pods: pods(old, current), Observed: true, Partition: 1},
			pair:      pair{obs: map[int]Observation{0: together(hotStandby), 1: together(hotStandby)}, leases: map[int]int{0: 25, 1: 26}},
			partition: 0, phase: Progressing},
		{name: "all replaced, not all ready", in: Input{Pods: pods(current, current), Observed: true, Partition: 0},
			partition: 0, phase: Progressing, silent: true},
		// The partition never drops back under a pod that was replaced.
		{name: "all replaced, partition was closed meanwhile", in: Input{Pods: pods(current, current), Observed: true, Partition: 2},
			partition: 0, phase: Progressing, silent: true},

		// What the settings rule out is refused before any pod is touched.
		{name: "replication off", in: Input{Pods: pods(old, old), Observed: true, Partition: 2, ReplicationOff: syncOff},
			partition: 2, phase: Blocked, reason: ReasonReplicationDisabled, says: syncOff, silent: true},
		{name: "peer settings changed", in: Input{Pods: pods(withSettings(old, "aaa"), withSettings(old, "aaa")), Observed: true, Partition: 2, PeerSettings: "bbb"},
			partition: 2, phase: Blocked, reason: ReasonPeerSettingsChanged, says: "dhcp-0, which still runs the previous settings", silent: true},
		{name: "peer settings of the running pods unknown", in: Input{Pods: pods(old, old), Observed: true, Partition: 2, PeerSettings: "bbb"},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}},
			partition: 1, phase: Progressing},
		{name: "peer settings unchanged", in: Input{Pods: pods(withSettings(old, "aaa"), withSettings(old, "aaa")), Observed: true, Partition: 2, PeerSettings: "aaa"},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}},
			partition: 1, phase: Progressing},

		// A corrected resource replaces the replacement that never joined,
		// whatever that pod is doing, as long as the untouched pod serves.
		{name: "correction, stuck replacement serves alone", in: Input{Pods: pods(old, stray), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: alone()}},
			partition: 1, phase: Progressing, says: "Replacing dhcp-1 again"},
		{name: "correction back to the running template", in: Input{Pods: pods(Pod{Present: true, Active: true, AtTarget: true, Baseline: true}, stray), Observed: true, Settled: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: kea(lb, syncing, down, false)}},
			partition: 1, phase: Progressing},
		{name: "correction, but the untouched pod stopped serving", in: Input{Pods: pods(old, stray), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: {NotRunning: exited}, 1: alone()}},
			partition: 2, phase: Waiting, reason: ReasonLeaseHolderNotConfirmed},
		{name: "correction that changes the peer settings again", in: Input{Pods: pods(withSettings(old, "aaa"), withSettings(stray, "bbb")), Observed: true, Partition: 2, PeerSettings: "ccc"},
			partition: 2, phase: Blocked, reason: ReasonPeerSettingsChanged, silent: true},

		// A new template arriving while the last pod of the previous rollout
		// joins: the pod that holds the leases is the one already replaced,
		// and no pod is left from before to vouch for anything.
		{name: "second rollout, previous one's last pod still joining", in: Input{Pods: pods(stray, stray), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: kea(lb, syncing, down, false), 1: alone()}},
			partition: 2, phase: Waiting, reason: ReasonReplacementNotJoined},
		{name: "second rollout, previous one's last pod not running", in: Input{Pods: pods(stray, stray), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: alone(), 1: {NotRunning: exited}}},
			partition: 2, phase: Waiting, reason: ReasonReplacementNotJoined},
		{name: "second rollout, pair in step again", in: Input{Pods: pods(stray, stray), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}, leases: map[int]int{0: 25, 1: 25}},
			partition: 1, phase: Progressing},

		// The user's approval replaces the pods as a plain rolling update.
		{name: "waived", in: Input{Pods: pods(old, old), Observed: true, Partition: 2, Waived: true, ReplicationOff: syncOff},
			partition: 0, phase: Waived, reason: ReasonWaived, silent: true},

		// Backup servers hold no client's only lease.
		{name: "backup server first", in: Input{Pods: pods(old, old, backup), Observed: true, Partition: 3},
			partition: 2, phase: Progressing, says: "backup server dhcp-2", silent: true},
		{name: "active server above a backup", in: Input{Pods: pods(old, old, Pod{Present: true, AtTarget: true}), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}},
			partition: 1, phase: Progressing},
		{name: "backup server last", in: Input{Pods: pods(backup, current, current), Observed: true, Partition: 1},
			partition: 0, phase: Progressing, silent: true},
		{name: "active pair above a backup, replacement not joined", in: Input{Pods: pods(backup, old, current), Observed: true, Partition: 2},
			pair:      pair{obs: map[int]Observation{1: alone(), 2: kea(lb, waiting, "", false)}},
			partition: 2, phase: Waiting, reason: ReasonReplacementNotJoined},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Decide(tc.in, &tc.pair)
			if got.Partition != tc.partition || got.Phase != tc.phase {
				t.Fatalf("partition %d, phase %s, want %d, %s\n%s: %s", got.Partition, got.Phase, tc.partition, tc.phase, got.Reason, got.Message)
			}
			if tc.reason != "" && got.Reason != tc.reason {
				t.Errorf("reason %s, want %s (%s)", got.Reason, tc.reason, got.Message)
			}
			if !strings.Contains(got.Message, tc.says) {
				t.Errorf("message %q does not say %q", got.Message, tc.says)
			}
			if tc.silent && tc.pair.asked != 0 {
				t.Errorf("asked the servers %d times, want none", tc.pair.asked)
			}
			if got.Message == "" || got.Reason == "" {
				t.Errorf("plan without reason or message: %+v", got)
			}
		})
	}
}

// TestNoStateOfTheReplacementClearsTheLeaseHolder goes through every HA
// state a replacement can report, with every state the old pod can be in,
// and every lease count: the old pod is cleared in exactly one situation,
// both serving together with the replacement holding the leases.
func TestNoStateOfTheReplacementClearsTheLeaseHolder(t *testing.T) {
	states := []string{waiting, syncing, haReady, lb, down, haStateCommunicationRecovery, "in-maintenance", "partner-in-maintenance", "terminated", "backup", ""}
	servers := map[string]Observation{
		"not running": {NotRunning: exited}, "no answer": {NoAnswer: true}, "unknown": {Err: "exec failed"}, "disabled": disabledByUser(),
	}
	for _, s := range states {
		for _, remote := range []string{lb, down, waiting, unavailable, ""} {
			for _, interrupted := range []bool{false, true} {
				servers[fmt.Sprintf("%s/sees %s/interrupted %t", s, remote, interrupted)] = kea(lb, s, remote, interrupted)
			}
		}
	}
	in := Input{Pods: pods(old, current), Observed: true, Partition: 1}
	cleared := 0
	for oldName, oldPod := range servers {
		for newName, newPod := range servers {
			for _, have := range []int{0, 24, 25, 26} {
				p := &pair{obs: map[int]Observation{0: oldPod, 1: newPod}, leases: map[int]int{0: 25, 1: have}}
				got := Decide(in, p)
				inStep := oldName == "load-balancing/sees load-balancing/interrupted false" && newName == oldName
				if want := inStep && have >= 25; (got.Partition == 0) != want {
					t.Errorf("old pod %q, replacement %q with %d of 25 leases: partition %d (%s: %s)", oldName, newName, have, got.Partition, got.Reason, got.Message)
				}
				if got.Partition == 0 {
					cleared++
				} else if got.Partition != 1 {
					t.Errorf("old pod %q, replacement %q: partition %d leaves the replaced pod below it", oldName, newName, got.Partition)
				}
			}
		}
	}
	if cleared != 2 {
		t.Errorf("the old pod was cleared in %d combinations, want 2 (25 and 26 leases)", cleared)
	}
}

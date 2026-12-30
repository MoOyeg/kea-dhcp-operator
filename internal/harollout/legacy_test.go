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

package harollout

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openshift/ocp-kea-dhcp/internal/leasefile"
)

// The clock of the legacy tests, and the settings token of the template that
// is rolling out.
const (
	legacyNow   = int64(1798550000)
	newSettings = "settings-new"
	hourLease   = 3600
	persistOff  = "lease-database.persist is false"
	skewed      = "differ by 61 seconds"
	all26       = "records all 26 leases"
)

// started is when the Kea containers of the legacy pods started: two hours
// before legacyNow.
var started = time.Unix(legacyNow-7200, 0)

// Pods rendered before template revision 6: legacyOld has never been
// replaced; its configuration was read and agrees with the new template.
var legacyOld = Pod{Present: true, Active: true, Baseline: true, Legacy: true, PeerSettings: newSettings, Started: started}

// files is a server's lease files read at legacyNow+skew: n leases for
// clients 0..n-1, the client of lease i having obtained it age[i] seconds
// before legacyNow (default: an hour's lease obtained 30 minutes ago).
func files(skew int64, n int, age map[int]int64) *leasefile.Snapshot {
	s := &leasefile.Snapshot{Now: legacyNow + skew, Leases: map[string]leasefile.Lease{}}
	for i := 0; i < n; i++ {
		a, ok := age[i]
		if !ok {
			a = 1800
		}
		addr := fmt.Sprintf("10.0.0.%d", 10+i)
		s.Leases[addr] = leasefile.Lease{Address: addr, HWAddr: fmt.Sprintf("02:00:00:00:00:%02x", i), ValidLifetime: hourLease,
			Expire: uint64(legacyNow - a + hourLease), SubnetID: 1}
	}
	return s
}

// fresh is 25 leases of which the last was obtained a minute ago.
func fresh() *leasefile.Snapshot { return files(0, 25, map[int]int64{24: 60}) }

// ended adds a lease that both servers recorded six minutes ago, for five
// minutes: it has been over for a minute.
func ended(s *leasefile.Snapshot) *leasefile.Snapshot {
	return withLease(s, "10.0.0.200", func(l *leasefile.Lease) {
		l.HWAddr, l.ValidLifetime, l.Expire, l.SubnetID = "02:00:00:00:00:c8", 300, uint64(legacyNow-60), 1
	})
}

// brief adds a lease that both servers recorded a minute ago, for 100
// seconds: it has 40 seconds left at legacyNow.
func brief(s *leasefile.Snapshot) *leasefile.Snapshot {
	return withLease(s, "10.0.0.201", func(l *leasefile.Lease) {
		l.HWAddr, l.ValidLifetime, l.Expire, l.SubnetID = "02:00:00:00:00:c9", 100, uint64(legacyNow+40), 1
	})
}

// ending is 25 leases of which the last was obtained a minute ago and
// 10.0.0.15 has 30 seconds left at legacyNow.
func ending(skew int64) *leasefile.Snapshot { return files(skew, 25, map[int]int64{5: 3570, 24: 60}) }

func without(s *leasefile.Snapshot, addr string) *leasefile.Snapshot {
	delete(s.Leases, addr)
	return s
}

func withLease(s *leasefile.Snapshot, addr string, edit func(*leasefile.Lease)) *leasefile.Snapshot {
	l := s.Leases[addr]
	l.Address = addr
	edit(&l)
	s.Leases[addr] = l
	return s
}

// The first step of the rolling update after an upgrade: both pods are from
// before template revision 6 and neither can be asked anything. Pod 1 is
// cleared only on what the two lease files show.
func TestLegacyFirstStep(t *testing.T) {
	notSettled := &leasefile.Unavailable{Reason: "a cleanup was running"}
	noFile := &leasefile.Unavailable{Reason: persistOff, Settled: true}
	edit := func(p Pod, f func(*Pod)) Pod { f(&p); return p }

	cases := []struct {
		name    string
		pods    []Pod
		leaving *leasefile.Snapshot
		staying *leasefile.Snapshot
		fileErr map[int]error
		// want
		cleared bool
		phase   Phase
		says    string
	}{
		{name: "same leases, one obtained a minute ago", leaving: fresh(), staying: fresh(),
			cleared: true, phase: Progressing, says: "records all 25 leases"},
		{name: "the pod that stays has more", leaving: fresh(), staying: files(0, 30, map[int]int64{24: 60}),
			cleared: true, phase: Progressing},
		{name: "the pod that stays read a renewal the other had not yet", leaving: fresh(),
			staying: withLease(fresh(), "10.0.0.12", func(l *leasefile.Lease) { l.Expire += 900 }),
			cleared: true, phase: Progressing},
		{name: "witness obtained just inside the limit", leaving: files(0, 25, map[int]int64{3: 600}), staying: files(0, 25, map[int]int64{3: 600}),
			cleared: true, phase: Progressing, says: "obtained 10m0s ago"},
		{name: "clocks 59 seconds apart", leaving: files(59, 25, map[int]int64{24: 60}), staying: fresh(),
			cleared: true, phase: Progressing},

		// Lease sets.
		{name: "as many leases, one of them another address", leaving: fresh(),
			staying: withLease(without(fresh(), "10.0.0.20"), "10.0.0.99", func(l *leasefile.Lease) { *l = fresh().Leases["10.0.0.20"] }),
			phase:   Waiting, says: "no matching record for 1 of the 25 leases in the lease file of dhcp-1 (for example 10.0.0.20)"},
		{name: "as many leases, one of them for another client", leaving: fresh(),
			staying: withLease(fresh(), "10.0.0.20", func(l *leasefile.Lease) { l.HWAddr = "02:00:00:00:00:ff" }),
			phase:   Waiting, says: "for example 10.0.0.20"},
		{name: "as many leases, one of them an older renewal", leaving: fresh(),
			staying: withLease(fresh(), "10.0.0.20", func(l *leasefile.Lease) { l.Expire -= 900 }),
			phase:   Waiting, says: "for example 10.0.0.20"},
		{name: "the pod that stays holds nothing", leaving: fresh(), staying: files(0, 0, nil),
			phase: Waiting, says: "no matching record for 25 of the 25 leases"},
		{name: "the pod that stays holds fewer", leaving: fresh(), staying: files(0, 24, nil),
			phase: Waiting, says: "for example 10.0.0.34"},

		// Nothing shows that the pod that stays still takes part.
		{name: "same leases, none obtained lately", leaving: files(0, 25, nil), staying: files(0, 25, nil),
			phase: Waiting, says: "obtained 30m0s ago, more than 10m0s"},
		{name: "witness obtained a second too long ago", leaving: files(0, 25, map[int]int64{3: 601}), staying: files(0, 25, map[int]int64{3: 601}),
			phase: Waiting, says: "obtained 10m1s ago"},
		{name: "the newest lease of the pod that leaves is not in the other, the rest is old",
			leaving: files(0, 25, nil), staying: withLease(files(0, 25, nil), "10.0.0.99", func(l *leasefile.Lease) {
				l.HWAddr, l.ValidLifetime, l.Expire, l.SubnetID = "02:00:00:00:00:99", hourLease, uint64(legacyNow+hourLease-5), 1
			}),
			phase: Waiting, says: "more than 10m0s"},
		{name: "no leases at all", leaving: files(0, 0, nil), staying: files(0, 0, nil),
			phase: Waiting, says: "record no unexpired lease in common"},
		{name: "Kea in the pod that stays started after the newest lease both record",
			pods:    pods(edit(legacyOld, func(p *Pod) { p.Started = time.Unix(legacyNow-30, 0) }), legacyOld),
			leaving: fresh(), staying: fresh(),
			phase: Waiting, says: "not obtained more than 60 seconds after Kea in dhcp-0 last started"},

		// The newest common lease is dated by the clock of whichever server
		// served the client, and that clock may be ahead of the other by as
		// much as Kea allows: a lease dated less than that after the start
		// of Kea in the pod that stays may have been obtained before it.
		{name: "Kea in the pod that stays started 40 seconds before the date of the newest common lease",
			pods:    pods(edit(legacyOld, func(p *Pod) { p.Started = time.Unix(legacyNow-100, 0) }), legacyOld),
			leaving: fresh(), staying: fresh(),
			phase: Waiting, says: "not obtained more than 60 seconds after Kea in dhcp-0 last started"},
		{name: "Kea in the pod that stays started 60 seconds before the date of the newest common lease",
			pods:    pods(edit(legacyOld, func(p *Pod) { p.Started = time.Unix(legacyNow-120, 0) }), legacyOld),
			leaving: fresh(), staying: fresh(),
			phase: Waiting, says: "last started"},
		{name: "Kea in the pod that stays started 61 seconds before the date of the newest common lease",
			pods:    pods(edit(legacyOld, func(p *Pod) { p.Started = time.Unix(legacyNow-121, 0) }), legacyOld),
			leaving: fresh(), staying: fresh(),
			cleared: true, phase: Progressing, says: "obtained 1m0s ago"},

		// A lease dated after both clocks was written before a clock was set
		// back. It is not a lease obtained just now, and with it no date in
		// the files says how long ago anything happened.
		{name: "the newest common lease is dated an hour ahead",
			leaving: files(0, 25, map[int]int64{24: -3600}), staying: files(0, 25, map[int]int64{24: -3600}),
			phase: Waiting, says: "(10.0.0.34) is dated 1h0m0s after the clocks of both pods"},
		{name: "the newest common lease is dated a second ahead",
			leaving: files(0, 25, map[int]int64{24: -1}), staying: files(0, 25, map[int]int64{24: -1}),
			phase: Waiting, says: "is dated 1s after the clocks of both pods"},
		{name: "a lease dated an hour ahead, and one obtained a minute ago",
			leaving: files(0, 25, map[int]int64{3: 60, 24: -3600}), staying: files(0, 25, map[int]int64{3: 60, 24: -3600}),
			phase: Waiting, says: "is dated 1h0m0s after the clocks of both pods"},
		{name: "the newest common lease is dated this second",
			leaving: files(0, 25, map[int]int64{24: 0}), staying: files(0, 25, map[int]int64{24: 0}),
			cleared: true, phase: Progressing, says: "obtained 0s ago"},
		{name: "the newest common lease is dated by the clock that is ahead",
			leaving: files(30, 25, map[int]int64{24: -30}), staying: files(0, 25, map[int]int64{24: -30}),
			cleared: true, phase: Progressing, says: "obtained 0s ago"},
		{name: "the newest common lease is dated a second after the clock that is ahead",
			leaving: files(0, 25, map[int]int64{24: -31}), staying: files(30, 25, map[int]int64{24: -31}),
			phase: Waiting, says: "is dated 1s after the clocks of both pods"},
		{name: "the age of the newest common lease is taken from the later clock",
			leaving: files(0, 25, map[int]int64{24: 580}), staying: files(30, 25, map[int]int64{24: 580}),
			phase: Waiting, says: "obtained 10m10s ago, more than 10m0s"},

		// A lease that is over is not one the servers hold in common.
		{name: "the only lease both record ended a minute ago", leaving: ended(files(0, 0, nil)), staying: ended(files(0, 0, nil)),
			phase: Waiting, says: "record no unexpired lease in common"},
		{name: "the newest lease both record ended a minute ago, the others are old",
			leaving: ended(files(0, 25, nil)), staying: ended(files(0, 25, nil)),
			phase: Waiting, says: "agree on 25 leases, but the newest lease both record was obtained 30m0s ago"},
		{name: "the newest lease both record is over by the clock of the pod that leaves",
			leaving: brief(files(50, 25, nil)), staying: brief(files(0, 25, nil)),
			phase: Waiting, says: "obtained 30m50s ago"},
		{name: "the newest lease both record runs by both clocks",
			leaving: brief(files(39, 25, nil)), staying: brief(files(0, 25, nil)),
			cleared: true, phase: Progressing, says: all26},

		// A lease counts until both clocks say it is over.
		{name: "a lease over by the clock of the pod that leaves, 50 seconds ahead, that the other does not have",
			leaving: brief(files(50, 25, map[int]int64{24: 60})), staying: fresh(),
			phase: Waiting, says: "no matching record for 1 of the 26 leases in the lease file of dhcp-1 (for example 10.0.0.201)"},
		{name: "a lease over by the clock of the pod that leaves, 50 seconds ahead, that the other has",
			leaving: brief(files(50, 25, map[int]int64{24: 60})), staying: brief(fresh()),
			cleared: true, phase: Progressing, says: all26},

		// A lease must run by the clock of the pod that stays: that is the
		// clock by which the address is given to someone else.
		{name: "a lease with 30 seconds left is over by the clock of the pod that stays, 50 seconds ahead",
			leaving: ending(0), staying: ending(50),
			phase: Waiting, says: "no matching record for 1 of the 25 leases in the lease file of dhcp-1 (for example 10.0.0.15): dhcp-0 records them, but by its own clock they have expired"},
		{name: "a lease with 30 seconds left ends this second by the clock of the pod that stays",
			leaving: ending(0), staying: ending(30),
			phase: Waiting, says: "by its own clock they have expired"},
		{name: "a lease with 30 seconds left has one left by the clock of the pod that stays",
			leaving: ending(0), staying: ending(29),
			cleared: true, phase: Progressing, says: "records all 25 leases"},
		{name: "a lease with 30 seconds left, the clock of the pod that stays behind",
			leaving: ending(0), staying: ending(-50),
			cleared: true, phase: Progressing},
		{name: "a lease that is over by the clock of the pod that stays, which has renewed it",
			leaving: ending(0), staying: withLease(ending(50), "10.0.0.15", func(l *leasefile.Lease) { l.Expire += 1800 }),
			cleared: true, phase: Progressing},
		{name: "one lease over by the clock of the pod that stays, another not there",
			leaving: ending(0), staying: without(ending(50), "10.0.0.21"),
			phase: Waiting, says: "no matching record for 2 of the 25 leases in the lease file of dhcp-1 (for example 10.0.0.15)"},
		{name: "Kea in the pod that stays is not running",
			pods:    pods(edit(legacyOld, func(p *Pod) { p.Started = time.Time{} }), legacyOld),
			leaving: fresh(), staying: fresh(),
			phase: Waiting, says: "Kea is not running in dhcp-0"},
		{name: "clocks 61 seconds apart", leaving: files(61, 25, map[int]int64{24: 60}), staying: fresh(),
			phase: Waiting, says: skewed},
		{name: "clocks 61 seconds apart the other way", leaving: files(-61, 25, map[int]int64{24: 60}), staying: fresh(),
			phase: Waiting, says: skewed},

		// No evidence.
		{name: "the files of the pod that leaves cannot be read", staying: fresh(), fileErr: map[int]error{1: notSettled},
			phase: Waiting, says: "The lease files of dhcp-1 show nothing: a cleanup was running"},
		{name: "the files of the pod that stays cannot be read", leaving: fresh(), fileErr: map[int]error{0: notSettled},
			phase: Waiting, says: "The lease files of dhcp-0 show nothing"},
		{name: "the pod that leaves writes no lease file", staying: fresh(), fileErr: map[int]error{1: noFile},
			phase: Blocked, says: "persist is false"},
		{name: "the pod that stays writes no lease file", leaving: fresh(), fileErr: map[int]error{0: noFile},
			phase: Blocked, says: "persist is false"},
		{name: "reading fails some other way", leaving: fresh(), fileErr: map[int]error{0: fmt.Errorf("exec: connection reset")},
			phase: Waiting, says: "connection reset"},
		{name: "nothing read and no reason given", leaving: fresh(),
			phase: Waiting, says: "they could not be read"},

		// Settings.
		{name: "the settings of the pod that stays are unknown",
			pods:    pods(edit(legacyOld, func(p *Pod) { p.PeerSettings = "" }), legacyOld),
			leaving: fresh(), staying: fresh(),
			phase: Waiting, says: "could not be read from its configuration"},
		{name: "the settings of the pod that stays differ from the new template",
			pods:    pods(edit(legacyOld, func(p *Pod) { p.PeerSettings = "config:other" }), legacyOld),
			leaving: fresh(), staying: fresh(),
			phase: Blocked, says: "changes how the HA peers reach each other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := Input{Pods: tc.pods, Observed: true, Partition: 2, PeerSettings: newSettings}
			if in.Pods == nil {
				in.Pods = pods(legacyOld, legacyOld)
			}
			p := &pair{files: map[int]*leasefile.Snapshot{0: tc.staying, 1: tc.leaving}, fileErr: tc.fileErr}
			got := Decide(in, p)
			want := 2
			if tc.cleared {
				want = 1
			}
			if got.Partition != want || got.Phase != tc.phase {
				t.Fatalf("partition %d, %s/%s, want partition %d, %s\n%s", got.Partition, got.Phase, got.Reason, want, tc.phase, got.Message)
			}
			if !tc.cleared && got.Reason != ReasonLeaseHolderNotConfirmed && got.Reason != ReasonPeerSettingsChanged {
				t.Errorf("reason %s", got.Reason)
			}
			if !strings.Contains(got.Message, tc.says) {
				t.Errorf("message does not say %q:\n%s", tc.says, got.Message)
			}
			if len(p.obs) == 0 && p.asked != len(p.read) {
				t.Errorf("asked %d things, of which %d lease files: a legacy pod has nothing to ask", p.asked, len(p.read))
			}
		})
	}
}

// The files of the pod that leaves are read before those of the pod that
// stays, so that a lease renewed in between counts for the pod that stays.
func TestLegacyReadsThePodThatLeavesFirst(t *testing.T) {
	p := &pair{files: map[int]*leasefile.Snapshot{0: fresh(), 1: fresh()}}
	Decide(Input{Pods: pods(legacyOld, legacyOld), Observed: true, Partition: 2, PeerSettings: newSettings}, p)
	if !reflect.DeepEqual(p.read, []int{1, 0}) {
		t.Errorf("lease files read in order %v, want the candidate (1) and then its partner (0)", p.read)
	}
	p = &pair{obs: map[int]Observation{1: together(lb)}, files: map[int]*leasefile.Snapshot{0: fresh(), 1: fresh()}}
	Decide(Input{Pods: pods(legacyOld, current), Observed: true, Partition: 1, PeerSettings: newSettings}, p)
	if !reflect.DeepEqual(p.read, []int{0, 1}) {
		t.Errorf("lease files read in order %v, want the candidate (0) and then its partner (1)", p.read)
	}
}

// The second step: pod 1 is the replacement and answers, pod 0 is the last
// legacy pod. Pod 0 is cleared only when the replacement serves in step with
// it and its lease file has every lease of pod 0's. Every HA state the
// replacement can report, against every relation of the two lease files.
func TestLegacySecondStep(t *testing.T) {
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
	const inStep = "load-balancing/sees load-balancing/interrupted false"
	old := func() *leasefile.Snapshot { return files(0, 25, nil) }
	replacements := map[string]struct {
		files *leasefile.Snapshot
		err   error
		holds bool
	}{
		"the same leases":    {files: old(), holds: true},
		"more leases":        {files: files(0, 26, nil), holds: true},
		"a later renewal":    {files: withLease(old(), "10.0.0.20", func(l *leasefile.Lease) { l.Expire += 60 }), holds: true},
		"no leases":          {files: files(0, 0, nil)},
		"one lease short":    {files: files(0, 24, nil)},
		"as many, one other": {files: withLease(without(old(), "10.0.0.20"), "10.0.0.99", func(l *leasefile.Lease) { *l = old().Leases["10.0.0.20"] })},
		"an older renewal":   {files: withLease(old(), "10.0.0.20", func(l *leasefile.Lease) { l.Expire -= 60 })},
		"another client":     {files: withLease(old(), "10.0.0.20", func(l *leasefile.Lease) { l.ClientID = "01:ff" })},
		// The replacement's clock decides whether it holds a lease.
		"its clock ahead, the leases run": {files: files(50, 25, nil), holds: true},
		"its clock an hour ahead":         {files: files(3600, 25, nil)},
		"unreadable":                      {err: &leasefile.Unavailable{Reason: "the lease files could not be read in one piece"}},
		"no lease file":                   {err: &leasefile.Unavailable{Reason: persistOff, Settled: true}},
	}
	in := Input{Pods: pods(legacyOld, current), Observed: true, Partition: 1, PeerSettings: newSettings}
	cleared := 0
	for name, replacement := range servers {
		for relation, r := range replacements {
			p := &pair{obs: map[int]Observation{1: replacement}, files: map[int]*leasefile.Snapshot{0: old(), 1: r.files},
				fileErr: map[int]error{1: r.err}}
			got := Decide(in, p)
			if want := name == inStep && r.holds; (got.Partition == 0) != want {
				t.Errorf("replacement %q with %s: partition %d (%s/%s: %s)", name, relation, got.Partition, got.Phase, got.Reason, got.Message)
			}
			switch got.Partition {
			case 0:
				cleared++
			case 1:
			default:
				t.Errorf("replacement %q with %s: partition %d leaves the replaced pod below it", name, relation, got.Partition)
			}
			if name != inStep && len(p.read) != 0 {
				t.Errorf("replacement %q: lease files read (%v) although it does not serve in step", name, p.read)
			}
		}
	}
	if cleared != 4 {
		t.Errorf("the legacy pod was cleared in %d combinations, want 4", cleared)
	}

	// What the user is told.
	for name, tc := range map[string]struct {
		replacement Observation
		files       *leasefile.Snapshot
		err         error
		phase       Phase
		reason      string
		says        string
	}{
		"in step with the leases": {together(lb), old(), nil, Progressing, ReasonInProgress, "its lease file records all 25 leases"},
		"in step without leases": {together(lb), files(0, 0, nil), nil, Waiting, ReasonReplacementMissingLeases,
			"Delete pod dhcp-1 so that it synchronizes when it starts again"},
		"joining":       {kea(lb, syncing, lb, false), old(), nil, Waiting, ReasonReplacementNotJoined, "is in HA state syncing"},
		"serving alone": {alone(), old(), nil, Blocked, ReasonReplacementIsolated, "started with an empty lease database"},
		"its lease file is off": {together(lb), nil, &leasefile.Unavailable{Reason: persistOff, Settled: true},
			Blocked, ReasonLeaseHolderNotConfirmed, "The lease files of dhcp-1 show nothing"},
	} {
		t.Run(name, func(t *testing.T) {
			p := &pair{obs: map[int]Observation{1: tc.replacement}, files: map[int]*leasefile.Snapshot{0: old(), 1: tc.files},
				fileErr: map[int]error{1: tc.err}}
			got := Decide(in, p)
			if got.Phase != tc.phase || got.Reason != tc.reason || !strings.Contains(got.Message, tc.says) {
				t.Errorf("%s/%s, want %s/%s saying %q:\n%s", got.Phase, got.Reason, tc.phase, tc.reason, tc.says, got.Message)
			}
		})
	}
}

// The second step with clocks that differ and leases about to end. The
// replacement must hold each lease by its own clock; dates in the files do
// not decide whether it takes part in the pair, because it says so itself.
func TestLegacySecondStepClocksAndExpiry(t *testing.T) {
	in := Input{Pods: pods(legacyOld, current), Observed: true, Partition: 1, PeerSettings: newSettings}
	for name, tc := range map[string]struct {
		legacy, replacement *leasefile.Snapshot
		state               Observation
		cleared             bool
		reason              string
		says, not           string
	}{
		"a lease with 30 seconds left is over by the replacement's clock, 50 seconds ahead": {
			legacy: ending(0), replacement: ending(50), state: together(lb), reason: ReasonLeaseHolderNotConfirmed,
			says: "(for example 10.0.0.15): dhcp-1 records them, but by its own clock they have expired", not: "Delete pod",
		},
		"it ends this second by the replacement's clock": {
			legacy: ending(0), replacement: ending(30), state: together(lb), reason: ReasonLeaseHolderNotConfirmed,
			says: "by its own clock they have expired", not: "Delete pod",
		},
		"it has a second left by the replacement's clock": {
			legacy: ending(0), replacement: ending(29), state: together(lb), cleared: true, reason: ReasonInProgress,
			says: "its lease file records all 25 leases",
		},
		"the replacement's clock is behind": {
			legacy: ending(0), replacement: ending(-50), state: together(lb), cleared: true, reason: ReasonInProgress,
		},
		"the replacement has the renewal": {
			legacy: ending(0), replacement: withLease(ending(50), "10.0.0.15", func(l *leasefile.Lease) { l.Expire += 1800 }),
			state: together(lb), cleared: true, reason: ReasonInProgress,
		},
		"over by the replacement's clock, and another lease it never fetched": {
			legacy: ending(0), replacement: without(ending(50), "10.0.0.21"), state: together(lb), reason: ReasonReplacementMissingLeases,
			says: "no matching record for 2 of the 25 leases", not: "by its own clock",
		},
		"the replacement's clock is ahead and it has no leases": {
			legacy: ending(0), replacement: files(50, 0, nil), state: together(lb), reason: ReasonReplacementMissingLeases,
			says: "Delete pod dhcp-1",
		},
		// The legacy pod's clock may be the one that is ahead: a lease it
		// takes for over still runs for the client.
		"a lease over by the legacy pod's clock, 50 seconds ahead, that the replacement never fetched": {
			legacy: brief(files(50, 25, nil)), replacement: files(0, 25, nil), state: together(lb), reason: ReasonReplacementMissingLeases,
			says: "no matching record for 1 of the 26 leases in the lease file of dhcp-0 (for example 10.0.0.201)",
		},
		"a lease over by the legacy pod's clock, 50 seconds ahead, that the replacement has": {
			legacy: brief(files(50, 25, nil)), replacement: brief(files(0, 25, nil)), state: together(lb), cleared: true, reason: ReasonInProgress,
			says: all26,
		},
		// Clocks further apart than Kea allows say nothing about each
		// other's leases, whatever state the replacement reports.
		"the replacement's clock is 61 seconds ahead": {
			legacy: files(0, 25, nil), replacement: files(61, 25, nil), state: together(lb), reason: ReasonLeaseHolderNotConfirmed,
			says: skewed,
		},
		"the legacy pod's clock is an hour ahead and takes every lease for over": {
			legacy: files(3600, 25, nil), replacement: files(0, 0, nil), state: together(lb), reason: ReasonLeaseHolderNotConfirmed,
			says: "differ by 3600 seconds",
		},
		"the clocks are 60 seconds apart": {
			legacy: files(60, 25, nil), replacement: files(0, 25, nil), state: together(lb), cleared: true, reason: ReasonInProgress,
		},
		// Dates and expired leases are what the first step goes by, where
		// nobody can be asked. Here the replacement reports its state.
		"a lease dated an hour ahead, the replacement in step": {
			legacy: files(0, 25, map[int]int64{24: -3600}), replacement: files(0, 25, map[int]int64{24: -3600}), state: together(lb),
			cleared: true, reason: ReasonInProgress,
		},
		"a lease dated an hour ahead, the replacement joining": {
			legacy: files(0, 25, map[int]int64{24: -3600}), replacement: files(0, 25, map[int]int64{24: -3600}), state: kea(lb, syncing, lb, false),
			reason: ReasonReplacementNotJoined,
		},
		"no lease that runs, the replacement in step": {
			legacy: ended(files(0, 0, nil)), replacement: ended(files(0, 0, nil)), state: together(lb),
			cleared: true, reason: ReasonInProgress, says: "records all 0 leases",
		},
		"no lease that runs, the replacement serving alone": {
			legacy: ended(files(0, 0, nil)), replacement: ended(files(0, 0, nil)), state: alone(),
			reason: ReasonReplacementIsolated,
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := &pair{obs: map[int]Observation{1: tc.state}, files: map[int]*leasefile.Snapshot{0: tc.legacy, 1: tc.replacement}}
			got := Decide(in, p)
			if want := map[bool]int{true: 0, false: 1}[tc.cleared]; got.Partition != want || got.Reason != tc.reason {
				t.Fatalf("partition %d, %s/%s; want partition %d and %s\n%s", got.Partition, got.Phase, got.Reason, want, tc.reason, got.Message)
			}
			if !strings.Contains(got.Message, tc.says) || (tc.not != "" && strings.Contains(got.Message, tc.not)) {
				t.Errorf("message should say %q and not %q:\n%s", tc.says, tc.not, got.Message)
			}
		})
	}
}

// With a partner that cannot be asked there is no rule for a pod that is
// down or for replacing a replacement again: those wait for the user.
func TestLegacyHasNoShortcuts(t *testing.T) {
	gone := legacyOld
	gone.Started = time.Time{}
	for name, tc := range map[string]struct {
		in   Input
		pair *pair
		want int
		says string
	}{
		"the pod to replace is down, its partner is legacy": {
			in:   Input{Pods: pods(legacyOld, gone), Observed: true, Partition: 2, PeerSettings: newSettings},
			pair: &pair{files: map[int]*leasefile.Snapshot{0: fresh()}, fileErr: map[int]error{1: &leasefile.Unavailable{Reason: "the dhcp4 container is waiting (CrashLoopBackOff)"}}},
			want: 2, says: "The lease files of dhcp-1 show nothing",
		},
		"replacing the replacement again, its partner is legacy": {
			in:   Input{Pods: pods(legacyOld, stray), Observed: true, Partition: 2, PeerSettings: newSettings},
			pair: &pair{obs: map[int]Observation{1: alone()}, files: map[int]*leasefile.Snapshot{0: fresh(), 1: files(0, 0, nil)}},
			want: 2, says: "is not replaced again on that basis",
		},
		"replacing a replacement that is down, its partner is legacy": {
			in:   Input{Pods: pods(legacyOld, stray), Observed: true, Partition: 2, PeerSettings: newSettings},
			pair: &pair{obs: map[int]Observation{1: {NotRunning: crashLoop}}, files: map[int]*leasefile.Snapshot{0: fresh()}},
			want: 2, says: "is not replaced again on that basis",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := Decide(tc.in, tc.pair)
			if got.Partition != tc.want || got.Phase != Waiting || got.Reason != ReasonLeaseHolderNotConfirmed || !strings.Contains(got.Message, tc.says) {
				t.Errorf("partition %d, %s/%s, want partition %d, Waiting/%s saying %q:\n%s",
					got.Partition, got.Phase, got.Reason, tc.want, ReasonLeaseHolderNotConfirmed, tc.says, got.Message)
			}
		})
	}
}

// The refusals that need no evidence come first for a legacy pair too, and
// approval waives the protection as for any pair.
func TestLegacyRefusalsAndApproval(t *testing.T) {
	in := Input{Pods: pods(legacyOld, legacyOld), Observed: true, Partition: 2, PeerSettings: newSettings, ReplicationOff: syncOff}
	p := &pair{files: map[int]*leasefile.Snapshot{0: fresh(), 1: fresh()}}
	if got := Decide(in, p); got.Partition != 2 || got.Phase != Blocked || got.Reason != ReasonReplicationDisabled || p.asked != 0 {
		t.Errorf("replication off: partition %d, %s/%s after asking %d things", got.Partition, got.Phase, got.Reason, p.asked)
	}
	in.ReplicationOff, in.Waived = "", true
	p = &pair{}
	if got := Decide(in, p); got.Partition != 0 || got.Phase != Waived || p.asked != 0 {
		t.Errorf("approved: partition %d, %s/%s after asking %d things", got.Partition, got.Phase, got.Reason, p.asked)
	}
}

// Pairs whose pods can be asked are never decided on lease files.
func TestCurrentPodsAreNotReadFromLeaseFiles(t *testing.T) {
	for name, in := range map[string]Input{
		"first step":  {Pods: pods(old, old), Observed: true, Partition: 2},
		"second step": {Pods: pods(old, current), Observed: true, Partition: 1},
	} {
		p := &pair{obs: map[int]Observation{0: together(lb), 1: together(lb)}, leases: map[int]int{0: 25, 1: 25},
			files: map[int]*leasefile.Snapshot{0: files(0, 0, nil), 1: fresh()}}
		got := Decide(in, p)
		if len(p.read) != 0 || got.Phase != Progressing {
			t.Errorf("%s: %s/%s, lease files read: %v", name, got.Phase, got.Reason, p.read)
		}
	}
}

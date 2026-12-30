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

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/harollout"
	lt "github.com/openshift/ocp-kea-dhcp/internal/leasefile/leasefiletest"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// These tests upgrade a pair that v0.0.40 (template revision 5) created: the
// StatefulSet, Services and ConfigMaps are the ones that release wrote
// (testdata/workload-golden-rev5), the pods are created from its pod
// template, and their Kea servers have no probe control socket. What the
// operator learns about them it reads from their configuration and their
// lease files, which rolloutWorld serves.

const (
	legacyFixture   = "dhcp4-ha-no-control-socket"
	legacyLeaseFile = "/var/lib/kea/kea-leases4.csv"
)

// newLegacyWorld starts the pair of the v0.0.40 fixture, each server with
// testLeases leases of which the last was obtained a minute ago, and
// reconciles with the current operator until it holds the pods' restart.
func newLegacyWorld(t *testing.T) *rolloutWorld {
	t.Helper()
	objs := rev5Objects(t, legacyFixture)
	for _, o := range objs {
		if sts, ok := o.(*appsv1.StatefulSet); ok {
			sts.UID, sts.Generation = types.UID("uid-"+sts.Name), 1
		}
	}
	server := legacyWorkloadFixtures()[legacyFixture].DeepCopyObject().(*keav1alpha1.KeaDhcp4Server)
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
		WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}, &appsv1.StatefulSet{}).
		WithObjects(append(objs, server)...).WithInterceptorFuncs(statefulSetGenerations()).Build()
	w := &rolloutWorld{t: t, c: c, mode: server.Spec.HighAvailability.Mode, kea: map[string]*simKea{}, link: true, sync: true,
		quiet: time.Minute, templates: map[string]corev1.PodTemplateSpec{}, now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	w.startOperator()
	template := w.sts().Spec.Template.DeepCopy()
	w.steps(3)
	for name, k := range w.kea {
		if !k.legacy {
			t.Fatalf("pod %s of the v0.0.40 template has a probe control socket", name)
		}
		k.leases, k.started = testLeases, w.now.Add(-2*time.Hour)
	}
	w.steps(2)
	if !equalTemplates(template, &w.sts().Spec.Template) {
		t.Fatal("the upgrade changed the pod template before the restart was approved")
	}
	if cond := conditionOf(w.server(), keav1alpha1.ConditionTypeRestartPending); cond == nil || cond.Status != condTrue {
		t.Fatalf("RestartPending = %+v, want True", cond)
	}
	if p := w.partition(); p != 2 {
		t.Fatalf("partition of the held pair is %d, want 2", p)
	}
	if len(w.inspected) != 0 {
		t.Fatalf("lease files read while nothing rolls out: %v", w.inspected)
	}
	w.warnings()
	return w
}

func equalTemplates(a, b *corev1.PodTemplateSpec) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// approveRestart is the user's go-ahead for the pods to pick up the new
// operator's pod template.
func (w *rolloutWorld) approveRestart() {
	w.t.Helper()
	s := w.server()
	if s.Annotations == nil {
		s.Annotations = map[string]string{}
	}
	s.Annotations[resources.ApproveRestartAnnotation] = resources.TemplateRevision
	if err := w.c.Update(context.Background(), s); err != nil {
		w.t.Fatal(err)
	}
}

// approveLeaseLoss is the user's go-ahead for the rollout without the
// protection.
func (w *rolloutWorld) approveLeaseLoss() {
	w.t.Helper()
	s := w.server()
	if s.Annotations == nil {
		s.Annotations = map[string]string{}
	}
	s.Annotations[resources.ApproveLeaseLossAnnotation] = w.sts().Annotations[resources.RolloutTemplateAnnotation]
	if err := w.c.Update(context.Background(), s); err != nil {
		w.t.Fatal(err)
	}
}

// pass lets time go by. While the servers do not reach each other, no lease
// one of them hands out reaches the other.
func (w *rolloutWorld) pass(d time.Duration) {
	w.now = w.now.Add(d)
	if !w.link || w.noClients {
		w.quiet += d
	}
	if w.noClients {
		w.aged += d
	}
}

// hold steps n times, an hour apart, and fails when a pod is replaced or the
// partition leaves want.
func (w *rolloutWorld) hold(n, want int, uids ...types.UID) {
	w.t.Helper()
	for i := 0; i < n; i++ {
		w.pass(time.Hour)
		w.step()
		for ordinal, uid := range uids {
			if got := w.uid(ordinal); got != uid {
				w.t.Fatalf("pod %d was replaced (now %q) while the rollout had to wait: %s", ordinal, got, w.condition().Message)
			}
		}
		if p := w.partition(); p != want {
			w.t.Fatalf("partition %d, want it held at %d: %s", p, want, w.condition().Message)
		}
	}
}

// finish steps until the rollout is over.
func (w *rolloutWorld) finish(before ...types.UID) {
	w.t.Helper()
	for i := 0; i < 20; i++ {
		w.step()
		if sts := w.sts(); w.partition() == 2 && sts.Status.CurrentRevision == sts.Status.UpdateRevision && i > 2 {
			break
		}
	}
	w.wantDone(before...)
	for name, k := range w.kea {
		if k.legacy {
			w.t.Errorf("pod %s still runs the v0.0.40 template", name)
		}
	}
}

// The upgrade of a healthy pair: the pods are replaced one at a time, each
// on what the lease files show, and nothing is lost.
func TestLegacyUpgradeStepsOnLeaseFiles(t *testing.T) {
	w := newLegacyWorld(t)
	pod0, pod1 := w.uid(0), w.uid(1)
	w.approveRestart()

	// The new template is stored with every pod behind the partition.
	w.reconcile()
	if p := w.partition(); p != 2 {
		t.Fatalf("partition right after the new template is %d, want 2", p)
	}
	w.syncStatefulSet()
	if w.uid(0) != pod0 || w.uid(1) != pod1 || len(w.inspected) != 0 {
		t.Fatalf("before the pair was checked: pod 0 replaced %t, pod 1 replaced %t, files read %v", w.uid(0) != pod0, w.uid(1) != pod1, w.inspected)
	}

	// First step: both pods are legacy. The pod that leaves is read first.
	w.reconcile()
	if p := w.partition(); p != 1 {
		t.Fatalf("partition %d after the first check, want 1: %s", p, w.condition().Message)
	}
	w.wantCondition(condFalse, harollout.ReasonInProgress, "the lease file of ha-test-dhcp4-0 records all 25 leases", "obtained 1m0s ago")
	if want := []string{w.podName(1) + " " + legacyLeaseFile, w.podName(0) + " " + legacyLeaseFile}; fmt.Sprint(w.inspected) != fmt.Sprint(want) {
		t.Fatalf("lease files read: %v, want %v", w.inspected, want)
	}
	w.syncStatefulSet()
	w.settle()
	w.syncStatefulSet()
	if w.uid(1) == pod1 || w.uid(1) == "" || w.uid(0) != pod0 {
		t.Fatalf("after the first step: pod 1 %q (was %q), pod 0 replaced %t", w.uid(1), pod1, w.uid(0) != pod0)
	}
	if k := w.kea[w.podName(1)]; k.legacy || k.leases != testLeases {
		t.Fatalf("the replacement: %+v", k)
	}

	// Second step: the replacement answers, the last legacy pod is read.
	w.inspected = nil
	w.reconcile()
	if p := w.partition(); p != 0 {
		t.Fatalf("partition %d after the second check, want 0: %s", p, w.condition().Message)
	}
	w.wantCondition(condFalse, harollout.ReasonInProgress, "ha-test-dhcp4-1 serves in HA state load-balancing with it",
		"its lease file records all 25 leases")
	if want := []string{w.podName(0) + " " + legacyLeaseFile, w.podName(1) + " " + legacyLeaseFile}; fmt.Sprint(w.inspected) != fmt.Sprint(want) {
		t.Fatalf("lease files read: %v, want %v", w.inspected, want)
	}
	w.finish(pod0, pod1)
	if got := w.warnings(); len(got) != 0 {
		t.Errorf("warnings during a healthy upgrade: %v", got)
	}

	// The next rollout has no legacy pod and reads no lease file.
	w.inspected = nil
	pod0, pod1 = w.uid(0), w.uid(1)
	w.change(newLifetime(7200))
	w.finish(pod0, pod1)
	if len(w.inspected) != 0 {
		t.Errorf("lease files read for pods that can be asked: %v", w.inspected)
	}
}

// Two servers with as many leases, or as many rows, that are not the same
// leases: the pod is not cleared until they are.
func TestLegacyUpgradeDivergentLeases(t *testing.T) {
	swapped := func(w *rolloutWorld) func(int64) []string {
		return func(now int64) []string {
			rows := w.leaseRows(&simKea{leases: testLeases}, now)
			rows[7] = lt.Row("192.0.2.77", 77, 3600, now+1800)
			return rows
		}
	}
	t.Run("first step, as many leases", func(t *testing.T) {
		w := newLegacyWorld(t)
		pod0, pod1 := w.uid(0), w.uid(1)
		w.kea[w.podName(0)].rows = swapped(w)
		w.approveRestart()
		w.steps(3)
		w.wantCondition(condFalse, harollout.ReasonLeaseHolderNotConfirmed, "no matching record for 1 of the 25 leases", "192.0.2.17")
		w.pass(rolloutWaitGrace + time.Second)
		w.hold(20, 2, pod0, pod1)
		w.wantCondition(condTrue, harollout.ReasonLeaseHolderNotConfirmed, "192.0.2.17", resources.ApproveLeaseLossAnnotation)
		if got := w.warnings(); fmt.Sprint(got) != fmt.Sprint([]string{harollout.ReasonLeaseHolderNotConfirmed}) {
			t.Errorf("warnings %v, want one %s", got, harollout.ReasonLeaseHolderNotConfirmed)
		}
		// The pair synchronizes (as when its HA link comes back).
		w.kea[w.podName(0)].rows = nil
		w.finish(pod0, pod1)
	})
	t.Run("first step, as many rows", func(t *testing.T) {
		w := newLegacyWorld(t)
		pod0, pod1 := w.uid(0), w.uid(1)
		// Pod 0 deleted a lease that pod 1 renewed: 26 rows each.
		w.kea[w.podName(0)].rows = func(now int64) []string {
			rows := w.leaseRows(&simKea{leases: testLeases}, now)
			return append(rows, lt.Row("192.0.2.12", 2, 0, now))
		}
		w.kea[w.podName(1)].rows = func(now int64) []string {
			rows := w.leaseRows(&simKea{leases: testLeases}, now)
			return append(rows, lt.Row("192.0.2.12", 2, 3600, now+3000))
		}
		w.approveRestart()
		w.steps(3)
		w.hold(5, 2, pod0, pod1)
		w.wantCondition(condTrue, harollout.ReasonLeaseHolderNotConfirmed, "192.0.2.12")
	})
	t.Run("first step, very different row counts and the same leases", func(t *testing.T) {
		w := newLegacyWorld(t)
		pod0, pod1 := w.uid(0), w.uid(1)
		// Pod 0 has a long history of renewals and of leases that are gone,
		// pod 1 was cleaned up a moment ago.
		w.kea[w.podName(0)].rows = func(now int64) []string {
			var rows []string
			for round := int64(8); round > 0; round-- {
				for i := 0; i < testLeases; i++ {
					rows = append(rows, lt.Row(fmt.Sprintf("192.0.2.%d", 10+i), i, 3600, now-round*900))
				}
			}
			rows = append(rows, lt.Row("192.0.2.90", 90, 3600, now+900), lt.Row("192.0.2.90", 90, 0, now-600))
			return append(rows, w.leaseRows(&simKea{leases: testLeases}, now)...)
		}
		w.approveRestart()
		w.finish(pod0, pod1)
	})
	t.Run("second step, as many leases", func(t *testing.T) {
		w := newLegacyWorld(t)
		pod0, pod1 := w.uid(0), w.uid(1)
		w.approveRestart()
		w.steps(2)
		w.syncStatefulSet()
		if w.uid(1) == pod1 || w.uid(1) == "" {
			t.Fatalf("pod 1 was not replaced: %s", w.condition().Message)
		}
		// The replacement serves in step and holds as many leases, one of
		// which is not the legacy pod's.
		replacement := w.uid(1)
		w.kea[w.podName(1)].rows = swapped(w)
		w.steps(2)
		w.wantCondition(condFalse, harollout.ReasonReplacementMissingLeases, "192.0.2.17", "Delete pod ha-test-dhcp4-1")
		w.pass(rolloutWaitGrace + time.Second)
		w.hold(20, 1, pod0, replacement)
		w.wantCondition(condTrue, harollout.ReasonReplacementMissingLeases)
		// Doing what the message says.
		w.deleteReplacement()
		w.finish(pod0, pod1)
	})
}

// The servers lose each other before the first step, and again after it.
func TestLegacyUpgradeCommunicationFailure(t *testing.T) {
	t.Run("before the first pod", func(t *testing.T) {
		w := newLegacyWorld(t)
		pod0, pod1 := w.uid(0), w.uid(1)
		w.link = false
		w.settle()
		w.approveRestart()
		// Nothing has happened since: the files agree, and the last lease
		// both recorded is recent. That is all the files can show.
		w.steps(2)
		if p := w.partition(); p != 1 || w.uid(0) != pod0 || w.uid(1) == pod1 {
			t.Fatalf("partition %d, pod 0 replaced %t, pod 1 replaced %t: %s", p, w.uid(0) != pod0, w.uid(1) != pod1, w.condition().Message)
		}
		// The replacement cannot join, and the lease holder stays.
		w.steps(2)
		replacement := w.uid(1)
		w.elapse()
		w.hold(10, 1, pod0, replacement)
		w.wantCondition(condTrue, harollout.ReasonReplacementIsolated)
		w.wantLeases(testLeases, 0)
	})
	t.Run("before the first pod, for a while", func(t *testing.T) {
		w := newLegacyWorld(t)
		pod0, pod1 := w.uid(0), w.uid(1)
		w.link = false
		w.settle()
		// Pod 1 hands out a lease that pod 0 never hears of.
		w.pass(20 * time.Minute)
		w.kea[w.podName(1)].leases++
		w.approveRestart()
		w.steps(3)
		w.wantCondition(condFalse, harollout.ReasonLeaseHolderNotConfirmed, "no matching record for 1 of the 26 leases")
		w.hold(20, 2, pod0, pod1)
		// The lease expires unreplicated; the files agree again, on leases
		// that are all old.
		w.kea[w.podName(1)].leases--
		w.hold(3, 2, pod0, pod1)
		w.wantCondition(condTrue, harollout.ReasonLeaseHolderNotConfirmed, "more than 10m0s", "when a client next obtains or renews a lease")
		// The link is back and a client renews.
		w.link, w.quiet = true, 30*time.Second
		w.settle()
		w.finish(pod0, pod1)
	})
	t.Run("after the first pod", func(t *testing.T) {
		w := newLegacyWorld(t)
		pod0, pod1 := w.uid(0), w.uid(1)
		w.approveRestart()
		w.steps(2)
		w.link = false
		w.syncStatefulSet()
		w.steps(2)
		replacement := w.uid(1)
		if replacement == pod1 || replacement == "" || w.kea[w.podName(1)].state != "waiting" {
			t.Fatalf("the replacement: uid %q, %+v", replacement, w.kea[w.podName(1)])
		}
		w.wantCondition(condFalse, harollout.ReasonReplacementNotJoined, "is in HA state waiting")
		w.elapse()
		w.step()
		w.wantCondition(condTrue, harollout.ReasonReplacementIsolated, "started with an empty lease database")
		w.hold(20, 1, pod0, replacement)
		w.wantLeases(testLeases, 0)

		// The link comes back. Kea brings both to the normal state without
		// fetching anything: the replacement still holds nothing of what the
		// lease holder went on handing out.
		w.link, w.quiet = true, time.Minute
		w.settle()
		w.hold(5, 1, pod0, replacement)
		w.wantCondition(condTrue, harollout.ReasonReplacementMissingLeases, "no matching record for 25 of the 25 leases", "Delete pod ha-test-dhcp4-1")
		w.deleteReplacement()
		w.finish(pod0, pod1)
	})
}

// An operator that restarts at any point decides the same from the
// StatefulSet, the pods and the files.
func TestLegacyUpgradeSurvivesOperatorRestarts(t *testing.T) {
	w := newLegacyWorld(t)
	pod0, pod1 := w.uid(0), w.uid(1)
	restart := func(what string, wantPartition int) {
		t.Helper()
		w.startOperator()
		w.reconcile()
		if p := w.partition(); p != wantPartition {
			t.Fatalf("partition after a restart %s is %d, want %d: %s", what, p, wantPartition, w.condition().Message)
		}
	}
	restart("while the pods' restart is held", 2)
	w.approveRestart()
	w.reconcile()
	restart("right after the new template was stored", 2)
	w.syncStatefulSet()
	// The files cannot be read for now.
	unreadable := func(int64) ([]byte, error) { return nil, fmt.Errorf("command terminated with exit code 1") }
	w.kea[w.podName(0)].inspect = unreadable
	restart("while the lease files cannot be read", 2)
	w.kea[w.podName(0)].inspect = nil
	restart("with readable lease files", 1)
	restart("with the first pod cleared and not yet deleted", 1)
	w.link = false
	w.syncStatefulSet()
	w.steps(2)
	replacement := w.uid(1)
	if replacement == pod1 || w.uid(0) != pod0 {
		t.Fatalf("pod 1 replaced %t, pod 0 replaced %t", replacement != pod1, w.uid(0) != pod0)
	}
	for i := 0; i < 5; i++ {
		restart("while the replacement waits for its partner", 1)
		w.syncStatefulSet()
	}
	w.link = true
	w.settle()
	restart("with the replacement in step and holding the leases", 0)
	restart("with the last legacy pod cleared and not yet deleted", 0)
	w.syncStatefulSet()
	w.settle()
	restart("while the last pod is being created", 0)
	w.steps(3)
	restart("after the last pod joined", 2)
	w.finish(pod0, pod1)
}

// Kea cleans its lease files up in the background. Files that change while
// they are read are not evidence; files of a cleanup that is under way are
// read the way Kea would load them.
func TestLegacyUpgradeCleanupDuringInspection(t *testing.T) {
	w := newLegacyWorld(t)
	pod0, pod1 := w.uid(0), w.uid(1)
	// Every reading of pod 0 catches the cleanup moving a file.
	moving := func(now int64) ([]byte, error) {
		files := map[string]string{lt.Previous: lt.File(), lt.Current: lt.File(w.leaseRows(&simKea{leases: testLeases}, now)...)}
		after := lt.ListingOf(files)
		after[lt.Copy] = "4711 100 1798550000"
		return lt.OutputWith(now, lt.ListingOf(files), files, after), nil
	}
	w.kea[w.podName(0)].inspect = moving
	w.approveRestart()
	w.steps(3)
	w.wantCondition(condFalse, harollout.ReasonLeaseHolderNotConfirmed, "could not be read in one piece", "file .1 changed")
	w.hold(10, 2, pod0, pod1)

	// The cleanup is under way and its files hold still: the previous
	// result has leases that the journal set aside deletes or renews.
	w.kea[w.podName(0)].inspect = func(now int64) ([]byte, error) {
		rows := w.leaseRows(&simKea{leases: testLeases}, now)
		stale := make([]string, 0, testLeases+1)
		for i := 0; i < testLeases; i++ {
			stale = append(stale, lt.Row(fmt.Sprintf("192.0.2.%d", 10+i), i, 3600, now-60))
		}
		stale = append(stale, lt.Row("192.0.2.90", 90, 3600, now+900))
		return lt.Output(now, map[string]string{
			lt.Previous: lt.File(stale...),
			lt.Copy:     lt.File(append([]string{lt.Row("192.0.2.90", 90, 0, now-30)}, rows[:20]...)...),
			lt.Current:  lt.File(rows[20:]...),
		}), nil
	}
	w.step()
	if p := w.partition(); p != 1 {
		t.Fatalf("partition %d with a cleanup under way: %s", p, w.condition().Message)
	}
	w.kea[w.podName(0)].inspect = nil
	w.finish(pod0, pod1)
}

// noCommonLease is what the condition says of a pair whose lease files show
// no lease that both servers hold.
const noCommonLease = "record no unexpired lease in common"

// What rules the lease files out as evidence keeps both pods, says so, and
// leaves the approval as the way through.
func TestLegacyUpgradeWithoutUsableLeaseFiles(t *testing.T) {
	withLeaseDatabase := func(db string) func(w *rolloutWorld) {
		return func(w *rolloutWorld) {
			for _, k := range w.kea {
				k.config = []byte(strings.Replace(string(k.config), `"Dhcp4": {`, `"Dhcp4": { "lease-database": `+db+`,`, 1))
			}
		}
	}
	for name, tc := range map[string]struct {
		setup func(w *rolloutWorld)
		// atOnce: reported as blocked without the grace period.
		atOnce bool
		says   string
		// later is what is said hours on, when no client has come and
		// every lease has run out; "" for the same.
		later string
	}{
		"persistence disabled": {setup: withLeaseDatabase(`{"type": "memfile", "persist": false}`), atOnce: true,
			says: "lease-database.persist is false"},
		"a lease file outside the lease volume": {setup: withLeaseDatabase(`{"type": "memfile", "name": "/tmp/leases.csv"}`), atOnce: true,
			says: "not in /var/lib/kea"},
		"lease checks that change leases on load": {atOnce: true, says: "sanity-checks.lease-checks", setup: func(w *rolloutWorld) {
			for _, k := range w.kea {
				k.config = []byte(strings.Replace(string(k.config), `"Dhcp4": {`, `"Dhcp4": { "sanity-checks": {"lease-checks": "fix-del"},`, 1))
			}
		}},
		"exec denied": {atOnce: false, says: "could not be read from its configuration", setup: func(w *rolloutWorld) {
			for _, k := range w.kea {
				k.denied = true
			}
		}},
		"no lease file where the configuration says": {says: "no lease file where its configuration says", setup: func(w *rolloutWorld) {
			w.kea[w.podName(1)].inspect = func(now int64) ([]byte, error) { return lt.Output(now, map[string]string{}), nil }
		}},
		"lease files too large to read": {says: "more than the 16777216 the operator reads", setup: func(w *rolloutWorld) {
			w.kea[w.podName(0)].inspect = func(int64) ([]byte, error) {
				return []byte("kea-lease-files 1\nentry current 1 99999999 1\nend\ntoo-large 99999999\n"), nil
			}
		}},
		"a row that cannot be read": {says: "row 3 of lease file current cannot be read", setup: func(w *rolloutWorld) {
			w.kea[w.podName(1)].rows = func(now int64) []string {
				return []string{lt.Row("192.0.2.10", 0, 3600, now+900), "192.0.2.11,garbage"}
			}
		}},
		"output cut short": {says: "could not be read in one piece", setup: func(w *rolloutWorld) {
			k := w.kea[w.podName(1)]
			k.inspect = func(now int64) ([]byte, error) {
				out := lt.Output(now, map[string]string{lt.Current: lt.File(w.leaseRows(k, now)...)})
				return out[:len(out)/2], nil
			}
		}},
		"the pod has no shell tools": {says: "could not be listed", setup: func(w *rolloutWorld) {
			w.kea[w.podName(1)].inspect = func(int64) ([]byte, error) { return []byte("sh: stat: not found\n"), nil }
		}},
		"no client for a long time": {says: "more than 10m0s", later: noCommonLease,
			setup: func(w *rolloutWorld) { w.quiet, w.noClients = 45*time.Minute, true }},
		"no leases": {says: noCommonLease, setup: func(w *rolloutWorld) {
			for _, k := range w.kea {
				k.leases = 0
			}
		}},
		"Kea in the pod that stays restarted since the last lease": {says: "not obtained more than 60 seconds after Kea in ha-test-dhcp4-0 last started", later: noCommonLease, setup: func(w *rolloutWorld) {
			w.kea[w.podName(0)].started = w.now.Add(-10 * time.Second)
			w.noClients = true
			w.settle()
		}},
		// Dates and leases that no longer run. Both servers record the same
		// rows in each of these.
		"the newest common lease is dated an hour ahead": {says: "is dated 1h0m0s after the clocks of both pods", setup: func(w *rolloutWorld) {
			for _, k := range w.kea {
				k.rows = func(now int64) []string {
					rows := w.leaseRows(&simKea{leases: testLeases - 1}, now)
					return append(rows, lt.Row("192.0.2.90", 90, 3600, now+3600+3600))
				}
			}
		}},
		"the only common lease ended a minute ago": {says: noCommonLease, setup: func(w *rolloutWorld) {
			for _, k := range w.kea {
				k.leases = 0
				k.rows = func(now int64) []string { return []string{lt.Row("192.0.2.90", 90, 300, now-60)} }
			}
		}},
		"the last row of a lease file is not finished": {says: "lease file current ends in the middle of a row", setup: func(w *rolloutWorld) {
			k := w.kea[w.podName(0)]
			k.inspect = func(now int64) ([]byte, error) {
				// What is cut off is the renewal of the lease before it.
				rows := w.leaseRows(k, now)
				file := lt.File(rows...) + strings.TrimSuffix(lt.Row("192.0.2.10", 0, 3600, now+3600), ",0")
				return lt.Output(now, map[string]string{lt.Current: file}), nil
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newLegacyWorld(t)
			pod0, pod1 := w.uid(0), w.uid(1)
			tc.setup(w)
			leases := w.kea[w.podName(0)].leases
			w.approveRestart()
			w.steps(3)
			status := condFalse
			if tc.atOnce {
				status = condTrue
			}
			w.wantCondition(status, harollout.ReasonLeaseHolderNotConfirmed, tc.says)
			w.pass(rolloutWaitGrace + time.Second)
			w.hold(10, 2, pod0, pod1)
			if tc.later != "" {
				tc.says = tc.later
			}
			w.wantCondition(condTrue, harollout.ReasonLeaseHolderNotConfirmed, tc.says, resources.ApproveLeaseLossAnnotation, "export them first")
			w.wantLeases(leases, leases)

			w.approveLeaseLoss()
			w.steps(8)
			if w.uid(0) == pod0 || w.uid(1) == pod1 {
				t.Fatal("the approved rollout did not replace both pods")
			}
			w.wantCondition(condFalse, harollout.ReasonNoRollout)
		})
	}
}

// ahead answers the lease file inspection of a server whose clock is d
// ahead of the other pod's, with the rows the pair has.
func (w *rolloutWorld) ahead(k *simKea, d time.Duration) {
	k.inspect = func(now int64) ([]byte, error) {
		return lt.Output(now+int64(d/time.Second), map[string]string{lt.Current: lt.File(w.leaseRows(k, now)...)}), nil
	}
}

// ending gives both servers the pair's leases, one of which was obtained a
// minute ago and one of which has left seconds to run at the time w.now.
func (w *rolloutWorld) ending(left time.Duration) {
	until := w.now.Add(left).Unix()
	for _, k := range w.kea {
		k.rows = func(now int64) []string {
			rows := w.leaseRows(&simKea{leases: testLeases - 1}, now)
			return append(rows, lt.Row("192.0.2.80", 80, 3600, until), lt.Row("192.0.2.81", 81, 3600, now-60+3600))
		}
	}
}

// A lease with 30 seconds left by the clock of the pod that leaves is over
// by the clock of the pod that stays, which is 50 seconds ahead: that pod
// would give the address to another client. Neither step replaces a pod on
// it. When the lease is over on both, the rollout goes on by itself.
func TestLegacyUpgradeHolderClockAhead(t *testing.T) {
	t.Run("first step", func(t *testing.T) {
		w := newLegacyWorld(t)
		pod0, pod1 := w.uid(0), w.uid(1)
		w.ending(30 * time.Second)
		w.ahead(w.kea[w.podName(0)], 50*time.Second)
		w.approveRestart()
		for i := 0; i < 4; i++ {
			w.step()
			w.pass(5 * time.Second)
		}
		if w.uid(0) != pod0 || w.uid(1) != pod1 || w.partition() != 2 {
			t.Fatalf("partition %d, pods replaced %t %t: %s", w.partition(), w.uid(0) != pod0, w.uid(1) != pod1, w.condition().Message)
		}
		w.wantCondition(condFalse, harollout.ReasonLeaseHolderNotConfirmed,
			"no matching record for 1 of the 26 leases", "(for example 192.0.2.80)", "ha-test-dhcp4-0 records them, but by its own clock they have expired")

		// 30 seconds after the test began the lease is over on both.
		w.pass(11 * time.Second)
		w.step()
		if p := w.partition(); p != 1 {
			t.Fatalf("partition %d once the lease is over on both: %s", p, w.condition().Message)
		}
		w.wantCondition(condFalse, harollout.ReasonInProgress, "records all 25 leases")
		for _, k := range w.kea {
			k.rows, k.inspect = nil, nil
		}
		w.finish(pod0, pod1)
	})
	t.Run("second step", func(t *testing.T) {
		w := newLegacyWorld(t)
		pod0, pod1 := w.uid(0), w.uid(1)
		w.approveRestart()
		w.steps(3)
		if w.partition() != 1 || w.uid(1) == pod1 || w.kea[w.podName(1)] == nil || w.kea[w.podName(1)].legacy {
			t.Fatalf("the first step did not replace pod 1: partition %d, %s", w.partition(), w.condition().Message)
		}
		replacement := w.uid(1)
		w.ending(30 * time.Second)
		w.ahead(w.kea[w.podName(1)], 50*time.Second)
		for i := 0; i < 4; i++ {
			w.step()
			w.pass(5 * time.Second)
		}
		if w.uid(0) != pod0 || w.uid(1) != replacement || w.partition() != 1 {
			t.Fatalf("partition %d, pods replaced %t %t: %s", w.partition(), w.uid(0) != pod0, w.uid(1) != replacement, w.condition().Message)
		}
		w.wantCondition(condFalse, harollout.ReasonLeaseHolderNotConfirmed,
			"(for example 192.0.2.80)", "ha-test-dhcp4-1 records them, but by its own clock they have expired")
		if msg := w.condition().Message; strings.Contains(msg, "Delete pod") {
			t.Errorf("the message asks for a pod to be deleted, which would not help: %s", msg)
		}

		w.pass(11 * time.Second)
		w.step()
		if p := w.partition(); p != 0 {
			t.Fatalf("partition %d once the lease is over on both: %s", p, w.condition().Message)
		}
		for _, k := range w.kea {
			k.rows, k.inspect = nil, nil
		}
		w.finish(pod0, pod1)
	})
}

// A lease file whose last row is not finished is not read around: the row
// may renew or remove a lease. The files are read again at the next
// reconcile, and the rollout goes on when they are whole. Both steps.
func TestLegacyUpgradeUnfinishedRow(t *testing.T) {
	unfinished := func(w *rolloutWorld, k *simKea) {
		k.inspect = func(now int64) ([]byte, error) {
			file := lt.File(w.leaseRows(k, now)...) + strings.TrimSuffix(lt.Row("192.0.2.10", 0, 0, now-1), ",0")
			return lt.Output(now, map[string]string{lt.Current: file}), nil
		}
	}
	w := newLegacyWorld(t)
	pod0, pod1 := w.uid(0), w.uid(1)
	for _, ordinal := range []int{1, 0} {
		w.kea[w.podName(ordinal)].inspect = nil
		unfinished(w, w.kea[w.podName(ordinal)])
		if ordinal == 1 {
			w.approveRestart()
		}
		w.steps(3)
		if w.uid(0) != pod0 || w.uid(1) != pod1 || w.partition() != 2 {
			t.Fatalf("pod %d's file unfinished: partition %d, pods replaced %t %t: %s", ordinal, w.partition(), w.uid(0) != pod0, w.uid(1) != pod1, w.condition().Message)
		}
		w.wantCondition(condFalse, harollout.ReasonLeaseHolderNotConfirmed, "The lease files of "+w.podName(ordinal)+" show nothing",
			"lease file current ends in the middle of a row")
		w.kea[w.podName(ordinal)].inspect = nil
	}

	// Whole again: the first step is cleared at the next reconcile.
	w.reconcile()
	if w.partition() != 1 {
		t.Fatalf("the first step with whole files: partition %d: %s", w.partition(), w.condition().Message)
	}

	// Second step: the file of the legacy pod, then that of the replacement.
	for _, ordinal := range []int{0, 1} {
		unfinished(w, w.kea[w.podName(ordinal)])
		w.steps(3)
		if w.uid(0) != pod0 || w.uid(1) == pod1 || w.partition() != 1 {
			t.Fatalf("second step, pod %d's file unfinished: partition %d, pods replaced %t %t: %s",
				ordinal, w.partition(), w.uid(0) != pod0, w.uid(1) != pod1, w.condition().Message)
		}
		w.wantCondition(condFalse, harollout.ReasonLeaseHolderNotConfirmed, "The lease files of "+w.podName(ordinal)+" show nothing",
			"lease file current ends in the middle of a row")
		w.kea[w.podName(ordinal)].inspect = nil
	}
	w.finish(pod0, pod1)
	if got := w.warnings(); len(got) != 0 {
		t.Errorf("warnings for files that were whole at the next reading: %v", got)
	}
}

// A lease file under a name of its own, in the lease volume, is read where
// the pod's configuration says.
func TestLegacyUpgradeReadsTheConfiguredLeaseFile(t *testing.T) {
	w := newLegacyWorld(t)
	pod0, pod1 := w.uid(0), w.uid(1)
	for _, k := range w.kea {
		k.config = []byte(strings.Replace(string(k.config), `"Dhcp4": {`, `"Dhcp4": { "lease-database": {"type": "memfile", "name": "site-a.csv", "lfc-interval": 60},`, 1))
	}
	w.approveRestart()
	w.steps(3)
	if len(w.inspected) < 2 || w.inspected[0] != w.podName(1)+" /var/lib/kea/site-a.csv" || w.inspected[1] != w.podName(0)+" /var/lib/kea/site-a.csv" {
		t.Fatalf("lease files read: %v", w.inspected)
	}
	if w.uid(1) == pod1 || w.uid(0) != pod0 {
		t.Fatalf("pod 1 replaced %t, pod 0 replaced %t: %s", w.uid(1) != pod1, w.uid(0) != pod0, w.condition().Message)
	}
}

// A change of how the peers reach each other that arrives with the upgrade
// is refused before any pod is replaced, from the configuration the legacy
// pods run with.
func TestLegacyUpgradeRefusesChangedPeerSettings(t *testing.T) {
	w := newLegacyWorld(t)
	pod0, pod1 := w.uid(0), w.uid(1)
	port := int32(8001)
	w.change(func(s *keav1alpha1.KeaDhcp4Server) { s.Spec.HighAvailability.HTTPListenerPort = &port })
	w.steps(3)
	w.wantCondition(condTrue, harollout.ReasonPeerSettingsChanged, "changes how the HA peers reach each other")
	w.hold(10, 2, pod0, pod1)
	if len(w.inspected) != 0 {
		t.Errorf("lease files read although the settings were refused: %v", w.inspected)
	}
	// Withdrawn: the pods still pick up the new template, on evidence.
	w.change(func(s *keav1alpha1.KeaDhcp4Server) { s.Spec.HighAvailability.HTTPListenerPort = nil })
	w.approveRestart()
	w.finish(pod0, pod1)
}

// A replacement that has to be replaced again while its partner is a legacy
// pod waits for the user: nothing can be asked of the pod that would stay.
func TestLegacyUpgradeDoesNotReplaceTheReplacementAgain(t *testing.T) {
	w := newLegacyWorld(t)
	pod0, pod1 := w.uid(0), w.uid(1)
	w.approveRestart()
	w.steps(2)
	// The replacement never gets as far as joining: its container fails.
	w.link = false
	w.syncStatefulSet()
	replacement := w.uid(1)
	if replacement == pod1 || replacement == "" || w.uid(0) != pod0 {
		t.Fatalf("pod 1 %q (was %q), pod 0 replaced %t: %s", replacement, pod1, w.uid(0) != pod0, w.condition().Message)
	}
	w.kea[w.podName(1)].crash = "CrashLoopBackOff"
	w.link = true
	w.settle()
	// The user changes the resource to correct it.
	w.change(newLifetime(7200))
	w.steps(3)
	w.pass(rolloutWaitGrace + time.Second)
	w.hold(10, 2, pod0, replacement)
	w.wantCondition(condTrue, harollout.ReasonLeaseHolderNotConfirmed, "is not replaced again on that basis", resources.ApproveLeaseLossAnnotation)
	w.wantLeases(testLeases)
}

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
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilexec "k8s.io/client-go/util/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

const (
	testOwnPod    = "own"
	testHCR       = "hs"
	testHComp     = resources.ComponentDhcp4
	testHObserved = "2026-12-06T10:00:00Z"
)

// status-get responses as Kea 3.0.2 formats them.
func statusGetJSON(dhcpState, ha string) []byte {
	if dhcpState == "" {
		dhcpState = `"disabled-by-db-connection": [  ], "disabled-by-local-command": [  ], "disabled-by-remote-command": [  ], "disabled-by-user": false, "globally-disabled": false`
	}
	haPart := ""
	if ha != "" {
		haPart = `"high-availability": [ ` + ha + ` ], `
	}
	return []byte(`[ { "arguments": { "dhcp-state": { ` + dhcpState + ` }, ` + haPart +
		`"multi-threading-enabled": true, "pid": 1, "sockets": { "status": "ready" }, "uptime": 12 }, "result": 0 } ]`)
}

func haJSON(local, state, peer, peerState string, interrupted bool, age int) string {
	return fmt.Sprintf(`{ "ha-mode": "hot-standby", "ha-servers": { "local": { "role": "primary", "scopes": [ "%s" ], "server-name": "%s", "state": "%s" }, `+
		`"remote": { "age": %d, "communication-interrupted": %t, "in-touch": true, "last-state": "%s", "role": "standby", "server-name": "%s", "unacked-clients": 0 } } }`,
		local, local, state, age, interrupted, peerState, peer)
}

type execResult struct {
	out []byte
	err error
}

type fakeExec struct {
	results map[string]execResult
	calls   []string
}

func (f *fakeExec) Exec(_ context.Context, namespace, pod, container string, command []string) ([]byte, error) {
	f.calls = append(f.calls, pod)
	if !reflect.DeepEqual(command, health.StatusCommand(health.Port(container))) {
		return nil, fmt.Errorf("unexpected command %q", command)
	}
	r, ok := f.results[pod]
	if !ok {
		return nil, fmt.Errorf("no result for %s/%s", namespace, pod)
	}
	return r.out, r.err
}

// testSTSRevision is the update revision of testStatefulSet, which keaPod
// gives every pod of a StatefulSet.
const testSTSRevision = "hs-dhcp4-rev2"

func testStatefulSet() *appsv1.StatefulSet {
	return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: resources.StatefulSetName(testHCR, testHComp), Namespace: testNamespaceDefault, UID: "uid-sts",
		Annotations: map[string]string{resources.TemplateRevisionAnnotation: resources.TemplateRevision}},
		Status: appsv1.StatefulSetStatus{UpdateRevision: testSTSRevision, CurrentRevision: testSTSRevision}}
}

func keaPod(name string, controller metav1.Object, kind string, running bool) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespaceDefault,
		Labels: resources.CommonLabels(testHCR, testHComp)}}
	if controller != nil {
		t := true
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: testAppsV1, Kind: kind, Name: controller.GetName(),
			UID: controller.GetUID(), Controller: &t}}
	}
	if kind == kindStatefulSet {
		p.Labels[appsv1.ControllerRevisionHashLabelKey] = testSTSRevision
	}
	cs := corev1.ContainerStatus{Name: testHComp, Ready: running, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	if !running {
		cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: testCrashLoop}}
		cs.RestartCount = 7
	}
	ready := corev1.ConditionFalse
	if running {
		ready = corev1.ConditionTrue
	}
	p.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{cs},
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}}
	return p
}

func collector(t *testing.T, ex PodExecutor, objs ...client.Object) instanceCollector {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).WithObjects(objs...).Build()
	now, _ := time.Parse(time.RFC3339, testHObserved)
	return instanceCollector{reader: c, exec: ex, now: func() time.Time { return now }}
}

type reported struct {
	conds     []keav1alpha1.ConditionStatus
	instances []keav1alpha1.InstanceStatus
	recheck   time.Duration
}

func report(c instanceCollector, workload client.Object, ha bool, ready, desired int32) reported {
	var r reported
	r.recheck = reportInstances(context.Background(), c, workload, testHCR, testHComp, ha, 1, ready, desired, &r.conds, &r.instances)
	return r
}

func (r reported) cond(t *testing.T, typ string) keav1alpha1.ConditionStatus {
	t.Helper()
	c := findCondition(r.conds, typ)
	if c == nil {
		t.Fatalf("no %s condition in %+v", typ, r.conds)
	}
	return *c
}

func TestHAStatusDistinguishesDegradedFromUnknown(t *testing.T) {
	sts := testStatefulSet()
	p0, p1 := keaPod("hs-dhcp4-0", sts, kindStatefulSet, true), keaPod("hs-dhcp4-1", sts, kindStatefulSet, true)
	inTouch := map[string]execResult{
		p0.Name: {out: statusGetJSON("", haJSON("server1", "hot-standby", "server2", "hot-standby", false, 1))},
		p1.Name: {out: statusGetJSON("", haJSON("server2", "hot-standby", "server1", "hot-standby", false, 2))},
	}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods/exec"}, p0.Name, errors.New("RBAC: denied"))

	cases := []struct {
		name                 string
		results              map[string]execResult
		ready                int32
		wantReady, wantHA    string
		wantReadyR, wantHAR  string
		wantInMsg            string
		wantHealth0, wantHA0 string
	}{
		{name: "in touch", results: inTouch, ready: 2,
			wantReady: condTrue, wantReadyR: reasonDeploymentReady, wantHA: condFalse, wantHAR: reasonPeersInTouch,
			wantHealth0: keav1alpha1.InstanceHealthReady, wantHA0: "hot-standby"},
		{name: "peer lost: degraded, still ready", ready: 1, results: map[string]execResult{
			p0.Name: {out: statusGetJSON("", haJSON("server1", "partner-down", "server2", "unavailable", true, 42))},
			p1.Name: {err: errors.New("container not found")},
		}, wantReady: condFalse, wantReadyR: reasonReadyReplicasNotReached, wantHA: condTrue, wantHAR: reasonPeerCommunicationLost,
			wantInMsg:   "last observation of server2 (state unavailable) was 42s old at " + testHObserved,
			wantHealth0: keav1alpha1.InstanceHealthReady, wantHA0: "partner-down"},
		{name: "exec denied: unknown, not degraded", ready: 2, results: map[string]execResult{
			p0.Name: {err: forbidden}, p1.Name: {err: forbidden},
		}, wantReady: condTrue, wantReadyR: reasonDeploymentReady, wantHA: condUnknown, wantHAR: reasonStatusCollectionDenied,
			wantInMsg: "not allowed to exec", wantHealth0: keav1alpha1.InstanceHealthUnknown},
		{name: "exec failed: unknown", ready: 2, results: map[string]execResult{
			p0.Name: {err: errors.New("i/o timeout")}, p1.Name: inTouch[p1.Name],
		}, wantReady: condTrue, wantReadyR: reasonDeploymentReady, wantHA: condUnknown, wantHAR: reasonStatusCollectionFailed,
			wantInMsg: "i/o timeout", wantHealth0: keav1alpha1.InstanceHealthUnknown},
		{name: "database lost: not ready with its own reason", ready: 1, results: map[string]execResult{
			p0.Name: {out: statusGetJSON(`"disabled-by-db-connection": [ 1 ], "disabled-by-user": false`,
				haJSON("server1", "hot-standby", "server2", "hot-standby", false, 1))},
			p1.Name: inTouch[p1.Name],
		}, wantReady: condFalse, wantReadyR: health.ReasonDatabaseUnavailable, wantHA: condFalse, wantHAR: reasonPeersInTouch,
			wantInMsg: "database connection", wantHealth0: keav1alpha1.InstanceHealthNotReady, wantHA0: "hot-standby"},
		// A replaced peer that is still fetching its partner's leases is not
		// ready, as its readiness probe says; the pair is in touch.
		{name: "new peer joining: not ready with its own reason", ready: 1, results: map[string]execResult{
			p0.Name: {out: statusGetJSON("", haJSON("server1", "syncing", "server2", "partner-down", false, 1))},
			p1.Name: {out: statusGetJSON("", haJSON("server2", "partner-down", "server1", "syncing", false, 1))},
		}, wantReady: condFalse, wantReadyR: health.ReasonHAJoining, wantHA: condFalse, wantHAR: reasonPeersInTouch,
			wantInMsg: "HA state syncing", wantHealth0: keav1alpha1.InstanceHealthNotReady, wantHA0: "syncing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := report(collector(t, &fakeExec{results: tc.results}, sts, p0, p1), sts, true, tc.ready, 2)
			ready, ha := r.cond(t, keav1alpha1.ConditionTypeReady), r.cond(t, keav1alpha1.ConditionTypeHADegraded)
			if ready.Status != tc.wantReady || ready.Reason != tc.wantReadyR {
				t.Errorf("Ready = %s/%s (%s), want %s/%s", ready.Status, ready.Reason, ready.Message, tc.wantReady, tc.wantReadyR)
			}
			if ha.Status != tc.wantHA || ha.Reason != tc.wantHAR {
				t.Errorf("HADegraded = %s/%s (%s), want %s/%s", ha.Status, ha.Reason, ha.Message, tc.wantHA, tc.wantHAR)
			}
			if !strings.Contains(ready.Message+" | "+ha.Message, tc.wantInMsg) {
				t.Errorf("messages %q / %q do not contain %q", ready.Message, ha.Message, tc.wantInMsg)
			}
			if len(r.instances) != 2 || r.instances[0].Pod != p0.Name {
				t.Fatalf("instances = %+v", r.instances)
			}
			in := r.instances[0]
			if in.Health != tc.wantHealth0 || in.ObservedTime != testHObserved {
				t.Errorf("instance 0 = %+v, want health %s", in, tc.wantHealth0)
			}
			if got := ""; in.HA != nil {
				got = in.HA.State
				if got != tc.wantHA0 {
					t.Errorf("instance 0 HA state %q, want %q", got, tc.wantHA0)
				}
			} else if tc.wantHA0 != "" {
				t.Errorf("instance 0 has no HA status, want state %q", tc.wantHA0)
			}
			if r.recheck != statusPollInterval {
				t.Errorf("recheck = %v, want %v for an HA server", r.recheck, statusPollInterval)
			}
		})
	}
}

func TestInstanceStatusFromPodState(t *testing.T) {
	sts := testStatefulSet()
	crashing := keaPod("hs-dhcp4-0", sts, kindStatefulSet, false)
	ex := &fakeExec{results: map[string]execResult{}}
	r := report(collector(t, ex, sts, crashing), sts, false, 0, 1)
	if len(ex.calls) != 0 {
		t.Errorf("exec'd into a pod whose Kea container is not running: %v", ex.calls)
	}
	ready := r.cond(t, keav1alpha1.ConditionTypeReady)
	if ready.Status != condFalse || ready.Reason != reasonKeaNotRunning || !strings.Contains(ready.Message, "CrashLoopBackOff") {
		t.Errorf("Ready = %+v, want False/%s naming CrashLoopBackOff", ready, reasonKeaNotRunning)
	}
	if findCondition(r.conds, keav1alpha1.ConditionTypeHADegraded) != nil {
		t.Error("a standalone server got HADegraded")
	}
	if r.recheck != statusPollInterval {
		t.Errorf("recheck = %v, want %v while not ready", r.recheck, statusPollInterval)
	}

	// A ready standalone server is not polled.
	running := keaPod("hs-dhcp4-0", sts, kindStatefulSet, true)
	ex = &fakeExec{results: map[string]execResult{running.Name: {out: statusGetJSON("", "")}}}
	if r := report(collector(t, ex, sts, running), sts, false, 1, 1); r.recheck != 0 || r.cond(t, keav1alpha1.ConditionTypeReady).Status != condTrue {
		t.Errorf("ready standalone server: recheck %v, conditions %+v", r.recheck, r.conds)
	}
}

// A Kea that runs but does not answer is an observation of that instance
// (NotReady, KeaNotResponding), not a failed collection: the command ran in
// the pod and it was Kea that gave no answer. Seen on cluster2 with a frozen
// Kea process, which the operator used to report as Unknown.
func TestUnansweredStatusGetIsNotResponding(t *testing.T) {
	sts := testStatefulSet()
	p0 := keaPod("hs-dhcp4-0", sts, kindStatefulSet, true)
	p1 := keaPod("hs-dhcp4-1", sts, kindStatefulSet, true)
	timedOut := fmt.Errorf("%w: wget: download timed out",
		utilexec.CodeExitError{Err: errors.New("command terminated with exit code 1"), Code: 1})
	ex := &fakeExec{results: map[string]execResult{
		p0.Name: {err: timedOut},
		p1.Name: {out: statusGetJSON("", haJSON("server2", "partner-down", "server1", "unavailable", true, 64))},
	}}
	r := report(collector(t, ex, sts, p0, p1), sts, true, 1, 2)
	in := r.instances[0]
	if in.Health != keav1alpha1.InstanceHealthNotReady || in.Reason != health.ReasonNotResponding ||
		!strings.Contains(in.Message, "download timed out") {
		t.Errorf("instance 0 = %+v, want NotReady/%s with wget's error", in, health.ReasonNotResponding)
	}
	if ready := r.cond(t, keav1alpha1.ConditionTypeReady); ready.Status != condFalse || ready.Reason != health.ReasonNotResponding {
		t.Errorf("Ready = %+v, want False/%s", ready, health.ReasonNotResponding)
	}
	// The peer that still answers reports the loss.
	if ha := r.cond(t, keav1alpha1.ConditionTypeHADegraded); ha.Status != condTrue || ha.Reason != reasonPeerCommunicationLost {
		t.Errorf("HADegraded = %+v, want True/%s", ha, reasonPeerCommunicationLost)
	}

	// When no server answers, nothing is known about the pair: Unknown, not
	// "in touch".
	ex = &fakeExec{results: map[string]execResult{p0.Name: {err: timedOut}, p1.Name: {err: timedOut}}}
	r = report(collector(t, ex, sts, p0, p1), sts, true, 0, 2)
	if ha := r.cond(t, keav1alpha1.ConditionTypeHADegraded); ha.Status != condUnknown {
		t.Errorf("HADegraded with no answering server = %+v, want Unknown", ha)
	}

	// An exec that did not run the command stays a failed collection.
	ex = &fakeExec{results: map[string]execResult{p0.Name: {err: errors.New("dial tcp: connection refused")},
		p1.Name: {out: statusGetJSON("", haJSON("server2", "hot-standby", "server1", "hot-standby", false, 1))}}}
	r = report(collector(t, ex, sts, p0, p1), sts, true, 2, 2)
	if in := r.instances[0]; in.Health != keav1alpha1.InstanceHealthUnknown || in.Reason != reasonStatusCollectionFailed {
		t.Errorf("instance 0 = %+v, want Unknown/%s", in, reasonStatusCollectionFailed)
	}
}

// Only pods the workload controls are exec'd into, whatever their labels:
// directly for a StatefulSet, through a ReplicaSet the Deployment controls.
func TestStatusCollectedOnlyFromOwnedPods(t *testing.T) {
	ok := map[string]execResult{}
	for _, n := range []string{testOwnPod, "impostor", "orphan", "foreign-rs"} {
		ok[n] = execResult{out: statusGetJSON("", "")}
	}

	sts := testStatefulSet()
	other := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: testOtherNS, Namespace: testNamespaceDefault, UID: "uid-other"}}
	ex := &fakeExec{results: ok}
	report(collector(t, ex, sts, keaPod(testOwnPod, sts, kindStatefulSet, true), keaPod("impostor", other, kindStatefulSet, true),
		keaPod("orphan", nil, "", true)), sts, false, 1, 1)
	if !reflect.DeepEqual(ex.calls, []string{testOwnPod}) {
		t.Errorf("StatefulSet: exec'd into %v, want only own", ex.calls)
	}

	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: resources.DeploymentName(testHCR, testHComp),
		Namespace: testNamespaceDefault, UID: "uid-deploy",
		Annotations: map[string]string{resources.TemplateRevisionAnnotation: resources.TemplateRevision}}}
	t1 := true
	rs := func(name string, owner types.UID) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespaceDefault, UID: types.UID("uid-" + name),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: testAppsV1, Kind: kindDeployment, Name: "d", UID: owner, Controller: &t1}}}}
	}
	ownRS, foreignRS := rs("rs-own", deploy.UID), rs("rs-foreign", "uid-someone-else")
	ex = &fakeExec{results: ok}
	report(collector(t, ex, deploy, ownRS, foreignRS, keaPod(testOwnPod, ownRS, "ReplicaSet", true),
		keaPod("foreign-rs", foreignRS, "ReplicaSet", true), keaPod("impostor", sts, kindStatefulSet, true)), deploy, false, 1, 1)
	if !reflect.DeepEqual(ex.calls, []string{testOwnPod}) {
		t.Errorf("Deployment: exec'd into %v, want only own", ex.calls)
	}
}

// Without an executor Ready is what it was before instance status existed.
// ConfigurationApplied does not need the executor; the server is looked at
// again because the rollout is not complete.
func TestNoExecutorKeepsReplicaBasedReady(t *testing.T) {
	sts := testStatefulSet()
	r := report(collector(t, nil, sts, keaPod("hs-dhcp4-0", sts, kindStatefulSet, true)), sts, true, 1, 2)
	ready := r.cond(t, keav1alpha1.ConditionTypeReady)
	if ready.Status != condFalse || ready.Reason != reasonReadyReplicasNotReached || ready.Message != "1/2 replicas ready" {
		t.Errorf("Ready = %+v", ready)
	}
	if r.instances != nil || findCondition(r.conds, keav1alpha1.ConditionTypeHADegraded) != nil {
		t.Errorf("without an executor: instances %+v, conditions %+v", r.instances, r.conds)
	}
	if applied := r.cond(t, keav1alpha1.ConditionTypeConfigApplied); applied.Status != condFalse ||
		applied.Reason != reasonRevisionProgressing || r.recheck != statusPollInterval {
		t.Errorf("ConfigurationApplied = %+v, recheck %v; want False/%s, rechecked", applied, r.recheck, reasonRevisionProgressing)
	}
}

// Pods held on an earlier template revision have no probe socket: the
// operator does not exec into them, and says why HA status is missing.
func TestHeldPodsAreNotCollected(t *testing.T) {
	for _, rev := range []string{"", "5"} {
		sts := testStatefulSet()
		sts.Annotations = map[string]string{}
		if rev != "" {
			sts.Annotations[resources.TemplateRevisionAnnotation] = rev
		}
		pod := keaPod("hs-dhcp4-0", sts, kindStatefulSet, true)
		ex := &fakeExec{results: map[string]execResult{pod.Name: {out: statusGetJSON("", "")}}}
		r := report(collector(t, ex, sts, pod), sts, true, 2, 2)
		if len(ex.calls) != 0 || r.instances != nil {
			t.Errorf("revision %q: exec'd %v, instances %+v", rev, ex.calls, r.instances)
		}
		if ha := r.cond(t, keav1alpha1.ConditionTypeHADegraded); ha.Status != condUnknown || ha.Reason != reasonProbeSocketPending {
			t.Errorf("revision %q: HADegraded = %+v", rev, ha)
		}
		if ready := r.cond(t, keav1alpha1.ConditionTypeReady); ready.Status != condTrue {
			t.Errorf("revision %q: Ready = %+v", rev, ready)
		}
	}
}

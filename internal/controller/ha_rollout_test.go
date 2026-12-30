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

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/harollout"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	"github.com/openshift/ocp-kea-dhcp/internal/leasefile"
	lt "github.com/openshift/ocp-kea-dhcp/internal/leasefile/leasefiletest"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// These tests run the reconciler against a StatefulSet controller and a
// pair of Kea servers that are both played by rolloutWorld. The StatefulSet
// controller follows the Kubernetes one: it creates a missing pod from the
// current revision below the partition and from the update revision at or
// above it, deletes at most one pod per pass, from the highest ordinal down
// to the partition, and never goes past a pod that is not ready. The Kea
// servers follow what TestHARolloutAgainstKea (internal/kea) observes from
// real ones.

const (
	testLeases = 25
	// testHAModeHotStandby and testRoleStandby name Kea's other HA mode and
	// the role of its second server.
	testHAModeHotStandby = identityMode
	testRoleStandby      = "standby"
)

// simKea is one Kea server of the pair.
type simKea struct {
	// crash says why the container is not running; "" when it runs.
	crash string
	// fresh: the server started with an empty lease file and has not served
	// together with its partner since.
	fresh bool
	// gaveUp: the server waited max-response-delay for its partner.
	gaveUp bool
	// denied: the operator may not exec into the pod.
	denied bool
	leases int
	// legacy: the pod was rendered before template revision 6 and has no
	// probe control socket. started is when its Kea container started, and
	// config the configuration its init container wrote.
	legacy  bool
	started time.Time
	config  []byte
	// rows, when set, are the rows of the server's lease file instead of one
	// row per lease; inspect, when set, is what reading the files prints.
	rows    func(now int64) []string
	inspect func(now int64) ([]byte, error)

	// What the server reports, derived by rolloutWorld.settle.
	state, sees string
	interrupted bool
}

type rolloutWorld struct {
	t      *testing.T
	c      client.Client
	rec    *KeaDhcp4ServerReconciler
	events *record.FakeRecorder
	now    time.Time
	mode   string

	kea map[string]*simKea
	// link: the two servers reach each other, when their peer settings
	// agree. sync: a server that joins fetches its partner's leases.
	// leaseCountFails: lease4-get-page does not answer.
	link, sync, leaseCountFails bool
	// templates holds the pod template of each revision.
	templates map[string]corev1.PodTemplateSpec
	uids      int
	execs     int
	// quiet is how long ago a client last obtained or renewed a lease, which
	// both servers recorded. With noClients none comes while time passes, and
	// aged is for how long that has been so.
	quiet, aged time.Duration
	noClients   bool
	// inspected lists the lease file readings: pod and path.
	inspected []string
}

// statefulSetGenerations sets metadata.generation and a UID on StatefulSet
// writes as the API server does.
func statefulSetGenerations() interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				obj.SetGeneration(1)
				obj.SetUID(types.UID("uid-" + obj.GetName()))
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if sts, ok := obj.(*appsv1.StatefulSet); ok {
				var old appsv1.StatefulSet
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &old); err != nil {
					return err
				}
				sts.Generation = old.Generation
				if !equality.Semantic.DeepEqual(old.Spec, sts.Spec) {
					sts.Generation++
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	}
}

// newRolloutWorld creates the server, lets the pair come up with testLeases
// leases on each side, and reconciles until nothing is rolling out.
func newRolloutWorld(t *testing.T, server *keav1alpha1.KeaDhcp4Server) *rolloutWorld {
	t.Helper()
	mode := server.Spec.HighAvailability.Mode
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
		WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}, &appsv1.StatefulSet{}).
		WithObjects(server).WithInterceptorFuncs(statefulSetGenerations()).Build()
	w := &rolloutWorld{t: t, c: c, mode: mode, kea: map[string]*simKea{}, link: true, sync: true, quiet: time.Minute,
		templates: map[string]corev1.PodTemplateSpec{}, now: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	w.startOperator()
	w.steps(4)
	for _, k := range w.kea {
		k.leases = testLeases
	}
	w.steps(2)
	if p := w.partition(); p != 2 {
		t.Fatalf("partition of the pair at rest is %d, want 2", p)
	}
	w.wantCondition(condFalse, harollout.ReasonNoRollout)
	w.warnings()
	return w
}

// startOperator replaces the reconciler with a new one, as a restart of the
// operator does: nothing it knew is kept.
func (w *rolloutWorld) startOperator() {
	w.events = record.NewFakeRecorder(1000)
	w.rec = &KeaDhcp4ServerReconciler{Client: w.c, Scheme: w.c.Scheme(), Recorder: w.events, Exec: w}
	w.rec.waits.now = func() time.Time { return w.now }
}

func (w *rolloutWorld) key() types.NamespacedName {
	return types.NamespacedName{Name: testDhcp4CR, Namespace: testNamespaceDefault}
}

func (w *rolloutWorld) server() *keav1alpha1.KeaDhcp4Server {
	w.t.Helper()
	return getDhcp4(w.t, w.c)
}

func (w *rolloutWorld) sts() *appsv1.StatefulSet {
	w.t.Helper()
	sts := &appsv1.StatefulSet{}
	if err := w.c.Get(context.Background(), types.NamespacedName{
		Name: resources.StatefulSetName(testDhcp4CR, testComponent4), Namespace: testNamespaceDefault}, sts); err != nil {
		w.t.Fatal(err)
	}
	return sts
}

func (w *rolloutWorld) partition() int { return statefulSetPartition(w.sts()) }

func (w *rolloutWorld) podName(i int) string {
	return fmt.Sprintf("%s-%d", resources.StatefulSetName(testDhcp4CR, testComponent4), i)
}

// pods returns the pods by ordinal.
func (w *rolloutWorld) pods() map[int]*corev1.Pod {
	w.t.Helper()
	var list corev1.PodList
	if err := w.c.List(context.Background(), &list, client.InNamespace(testNamespaceDefault)); err != nil {
		w.t.Fatal(err)
	}
	out := map[int]*corev1.Pod{}
	for i := range list.Items {
		if n, ok := podOrdinal(list.Items[i].Name); ok {
			out[n] = &list.Items[i]
		}
	}
	return out
}

// uid returns the UID of the pod at ordinal, "" when there is none. A pod
// that was replaced has a new one.
func (w *rolloutWorld) uid(i int) types.UID {
	if p := w.pods()[i]; p != nil {
		return p.UID
	}
	return ""
}

func (w *rolloutWorld) reconcile() ctrl.Result {
	w.t.Helper()
	res, err := w.rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: w.key()})
	if err != nil {
		w.t.Fatalf("reconcile: %v", err)
	}
	return res
}

// step is one reconcile followed by one pass of the StatefulSet controller
// and whatever the Kea servers do about it.
func (w *rolloutWorld) step() {
	w.t.Helper()
	w.reconcile()
	w.syncStatefulSet()
	w.settle()
}

func (w *rolloutWorld) steps(n int) {
	w.t.Helper()
	for i := 0; i < n; i++ {
		w.step()
	}
}

// change edits the server's spec.
func (w *rolloutWorld) change(edit func(s *keav1alpha1.KeaDhcp4Server)) {
	w.t.Helper()
	s := w.server()
	edit(s)
	s.Generation++
	if err := w.c.Update(context.Background(), s); err != nil {
		w.t.Fatal(err)
	}
}

// newLifetime is a change of the configuration that the peers do not have
// to agree on.
func newLifetime(seconds int32) func(*keav1alpha1.KeaDhcp4Server) {
	return func(s *keav1alpha1.KeaDhcp4Server) { s.Spec.ValidLifetime = &seconds }
}

// syncStatefulSet is one pass of the StatefulSet controller.
func (w *rolloutWorld) syncStatefulSet() {
	w.t.Helper()
	ctx := context.Background()
	sts := w.sts()
	n, partition := int(*sts.Spec.Replicas), statefulSetPartition(sts)
	rev := "rev-" + shortHash(sts.Spec.Template)
	w.templates[rev] = *sts.Spec.Template.DeepCopy()
	st := &sts.Status
	st.ObservedGeneration = sts.Generation
	if st.CurrentRevision == "" {
		st.CurrentRevision = rev
	}
	st.UpdateRevision = rev

	pods := w.pods()
	for i := 0; i < n; i++ {
		if pods[i] != nil {
			continue
		}
		from := st.UpdateRevision
		if i < partition {
			from = st.CurrentRevision
		}
		w.createPod(sts, i, from)
	}
	pods = w.pods()
	for target := n - 1; target >= partition; target-- {
		p := pods[target]
		if p.Labels[appsv1.ControllerRevisionHashLabelKey] != st.UpdateRevision {
			if err := w.c.Delete(ctx, p); err != nil {
				w.t.Fatal(err)
			}
			delete(pods, target)
			delete(w.kea, p.Name)
			break
		}
		if !podReady(p) {
			break
		}
	}
	w.settle()
	pods = w.pods()
	st.Replicas, st.ReadyReplicas, st.CurrentReplicas, st.UpdatedReplicas = int32(len(pods)), 0, 0, 0
	for _, p := range pods {
		if podReady(p) {
			st.ReadyReplicas++
		}
		switch p.Labels[appsv1.ControllerRevisionHashLabelKey] {
		case st.UpdateRevision:
			st.UpdatedReplicas++
		case st.CurrentRevision:
			st.CurrentReplicas++
		}
	}
	if int(st.UpdatedReplicas) == n && int(st.ReadyReplicas) == n {
		st.CurrentRevision, st.CurrentReplicas = st.UpdateRevision, st.UpdatedReplicas
	}
	if err := w.c.Status().Update(ctx, sts); err != nil {
		w.t.Fatal(err)
	}
}

func (w *rolloutWorld) createPod(sts *appsv1.StatefulSet, ordinal int, revision string) {
	w.t.Helper()
	tmpl, ok := w.templates[revision]
	if !ok {
		w.t.Fatalf("no pod template for revision %s", revision)
	}
	w.uids++
	yes := true
	labels := map[string]string{appsv1.ControllerRevisionHashLabelKey: revision}
	for k, v := range tmpl.Labels {
		labels[k] = v
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: w.podName(ordinal), Namespace: sts.Namespace, UID: types.UID(fmt.Sprintf("pod-%d", w.uids)),
			Labels: labels, Annotations: tmpl.Annotations,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: testAppsV1, Kind: kindStatefulSet, Name: sts.Name, UID: sts.UID, Controller: &yes}}},
		Spec: *tmpl.Spec.DeepCopy(),
	}
	if err := w.c.Create(context.Background(), pod); err != nil {
		w.t.Fatal(err)
	}
	// A new pod starts with an empty lease file.
	w.kea[pod.Name] = &simKea{fresh: true, started: w.now, legacy: !hasProbeSocket(pod, testComponent4), config: w.configOf(pod, ordinal)}
}

// configOf returns the configuration the init container of a pod selects:
// that of its ordinal's ConfigMap.
func (w *rolloutWorld) configOf(pod *corev1.Pod, ordinal int) []byte {
	w.t.Helper()
	for _, v := range pod.Spec.Volumes {
		if v.Name != fmt.Sprintf("kea-config-%d", ordinal) || v.ConfigMap == nil {
			continue
		}
		cm := &corev1.ConfigMap{}
		if err := w.c.Get(context.Background(), types.NamespacedName{Name: v.ConfigMap.Name, Namespace: pod.Namespace}, cm); err != nil {
			w.t.Fatalf("the ConfigMap pod %s mounts: %v", pod.Name, err)
		}
		return []byte(cm.Data[resources.ConfigFileName(testComponent4)])
	}
	w.t.Fatalf("pod %s mounts no configuration for ordinal %d", pod.Name, ordinal)
	return nil
}

// sameWire reports whether two servers' configurations let them talk.
func sameWire(a, b *simKea) bool {
	wa, errA := kea.HAWireSettings(a.config)
	wb, errB := kea.HAWireSettings(b.config)
	return errA == nil && errB == nil && wa == wb
}

// leaseRows are the rows of a server's lease file at now: one per lease, the
// same on every server that holds the lease, the last one obtained w.quiet
// ago and the others half an hour ago.
func (w *rolloutWorld) leaseRows(k *simKea, now int64) []string {
	if k.rows != nil {
		return k.rows(now)
	}
	rows := make([]string, 0, k.leases)
	for i := 0; i < k.leases; i++ {
		obtained := now - 1800 - int64(w.aged/time.Second)
		if i == testLeases-1 {
			obtained = now - int64(w.quiet/time.Second)
		}
		rows = append(rows, lt.Row(fmt.Sprintf("192.0.2.%d", 10+i), i, 3600, obtained+3600))
	}
	return rows
}

// deleteReplacement is what kubectl delete pod does to the pod a rollout
// replaces first, the one with the highest ordinal.
func (w *rolloutWorld) deleteReplacement() {
	w.t.Helper()
	p := w.pods()[1]
	if err := w.c.Delete(context.Background(), p); err != nil {
		w.t.Fatal(err)
	}
	delete(w.kea, p.Name)
}

// settle lets the Kea servers react to each other, and the kubelet report
// their containers and readiness.
func (w *rolloutWorld) settle() {
	w.t.Helper()
	pods := w.pods()
	reach := func(i, j int) bool {
		a, b := pods[i], pods[j]
		if a == nil || b == nil || !w.link {
			return false
		}
		ka, kb := w.kea[a.Name], w.kea[b.Name]
		if ka.crash != "" || kb.crash != "" {
			return false
		}
		sa, sb := a.Annotations[resources.HAPeerSettingsAnnotation], b.Annotations[resources.HAPeerSettingsAnnotation]
		if ka.legacy || kb.legacy {
			// A pod from before the annotation: what its configuration says.
			return sameWire(ka, kb)
		}
		return sa == sb
	}
	for i, j := range map[int]int{0: 1, 1: 0} {
		p := pods[i]
		if p == nil {
			continue
		}
		k := w.kea[p.Name]
		switch {
		case k.crash != "":
			k.state = ""
		case reach(i, j):
			partner := w.kea[pods[j].Name]
			if k.fresh && !k.gaveUp && w.sync && partner.leases > k.leases {
				// It fetches its partner's leases before it serves.
				k.leases = partner.leases
			}
			k.fresh, k.gaveUp = false, false
			k.state, k.sees, k.interrupted = w.mode, w.mode, false
		case k.fresh && !k.gaveUp:
			k.state, k.sees, k.interrupted = "waiting", "", false
		default:
			k.state, k.sees, k.interrupted = health.HAStatePartnerDown, "unavailable", true
		}
	}
	// A server that serves with its partner again after both served alone
	// keeps what it has: Kea only fetches again when the partner reports
	// leases it could not send.
	for _, p := range pods {
		k := w.kea[p.Name]
		cs := corev1.ContainerStatus{Name: testComponent4, State: corev1.ContainerState{
			Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(k.started)}}}
		ready := corev1.ConditionFalse
		if k.crash != "" {
			cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: k.crash}}
			cs.RestartCount = 5
		} else if k.legacy {
			// No readiness probe: ready as soon as the container runs.
			ready = corev1.ConditionTrue
		} else if s, err := health.Parse(w.statusGet(k)); err == nil && health.Assess(s, true, true).Ready {
			ready = corev1.ConditionTrue
		}
		want := corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{cs},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}}
		if !reflect.DeepEqual(p.Status, want) {
			p.Status = want
			if err := w.c.Status().Update(context.Background(), p); err != nil {
				w.t.Fatal(err)
			}
		}
	}
}

// elapse lets max-response-delay pass: a server still waiting for a partner
// it cannot reach starts serving without it.
func (w *rolloutWorld) elapse() {
	w.t.Helper()
	for _, k := range w.kea {
		if k.fresh {
			k.gaveUp = true
		}
	}
	w.now = w.now.Add(time.Minute)
	w.settle()
}

func (w *rolloutWorld) statusGet(k *simKea) []byte {
	return []byte(fmt.Sprintf(`[ { "arguments": { "dhcp-state": { "disabled-by-db-connection": [  ], "disabled-by-user": false }, `+
		`"high-availability": [ { "ha-mode": %q, "ha-servers": { "local": { "role": "primary", "server-name": "a", "state": %q }, `+
		`"remote": { "age": 1, "communication-interrupted": %t, "in-touch": %t, "last-state": %q, "role": "secondary", "server-name": "b" } } } ], `+
		`"sockets": { "status": "ready" } }, "result": 0 } ]`, w.mode, k.state, k.interrupted, k.sees != "", k.sees))
}

// Exec answers the operator's commands from the Kea servers.
func (w *rolloutWorld) Exec(_ context.Context, _, pod, container string, command []string) ([]byte, error) {
	w.execs++
	k := w.kea[pod]
	switch {
	case k == nil:
		return nil, fmt.Errorf("no pod %s", pod)
	case k.denied:
		return nil, apierrors.NewForbidden(corev1.Resource("pods/exec"), pod, errors.New("not allowed"))
	case reflect.DeepEqual(command, []string{"cat", "/etc/kea/kea-dhcp4.conf"}):
		return k.config, nil
	case len(command) == 5 && reflect.DeepEqual(command[:4], leasefile.InspectCommand("")[:4]):
		w.inspected = append(w.inspected, pod+" "+command[4])
		now := w.now.Unix()
		if k.inspect != nil {
			return k.inspect(now)
		}
		return lt.Output(now, map[string]string{lt.Current: lt.File(w.leaseRows(k, now)...)}), nil
	case k.legacy:
		// Nothing listens on the probe control socket's port.
		return nil, errors.New("command terminated with exit code 1: wget: can't connect to remote host (127.0.0.1): Connection refused")
	case reflect.DeepEqual(command, health.StatusCommand(health.Port(container))):
		return w.statusGet(k), nil
	case reflect.DeepEqual(command, health.LeaseCountCommand()):
		if w.leaseCountFails {
			return nil, errors.New("command terminated with exit code 1: no answer to lease4-get-page")
		}
		return []byte(strconv.Itoa(k.leases) + "\n"), nil
	}
	return nil, fmt.Errorf("unexpected command %q", command)
}

func (w *rolloutWorld) condition() *keav1alpha1.ConditionStatus {
	w.t.Helper()
	return conditionOf(w.server(), keav1alpha1.ConditionTypeRolloutBlocked)
}

func (w *rolloutWorld) wantCondition(status, reason string, inMessage ...string) {
	w.t.Helper()
	c := w.condition()
	if c == nil {
		w.t.Fatalf("no RolloutBlocked condition, want %s/%s", status, reason)
	}
	if c.Status != status || c.Reason != reason {
		w.t.Fatalf("RolloutBlocked is %s/%s, want %s/%s\n%s", c.Status, c.Reason, status, reason, c.Message)
	}
	for _, s := range inMessage {
		if !strings.Contains(c.Message, s) {
			w.t.Errorf("RolloutBlocked message does not say %q:\n%s", s, c.Message)
		}
	}
}

// warnings returns the reasons of the Warning events sent since the last
// call.
func (w *rolloutWorld) warnings() []string {
	var out []string
	for {
		select {
		case e := <-w.events.Events:
			if f := strings.Fields(e); len(f) > 1 && f[0] == corev1.EventTypeWarning {
				out = append(out, f[1])
			}
		default:
			return out
		}
	}
}

// wantLeases checks what the servers hold.
func (w *rolloutWorld) wantLeases(want ...int) {
	w.t.Helper()
	for i, n := range want {
		k := w.kea[w.podName(i)]
		if k == nil || k.leases != n {
			w.t.Errorf("server %d holds %+v, want %d leases", i, k, n)
		}
	}
}

// wantDone checks that the rollout completed with every pod replaced and
// every lease on both servers.
func (w *rolloutWorld) wantDone(before ...types.UID) {
	w.t.Helper()
	for i, uid := range before {
		if got := w.uid(i); got == uid || got == "" {
			w.t.Errorf("pod %d was not replaced (UID %s)", i, got)
		}
	}
	sts := w.sts()
	if p := statefulSetPartition(sts); p != 2 {
		w.t.Errorf("partition after the rollout is %d, want 2", p)
	}
	if sts.Status.CurrentRevision != sts.Status.UpdateRevision || sts.Status.ReadyReplicas != 2 {
		w.t.Errorf("the StatefulSet has not settled: %+v", sts.Status)
	}
	w.wantCondition(condFalse, harollout.ReasonNoRollout)
	w.wantLeases(testLeases, testLeases)
}

func hotStandbyServer() *keav1alpha1.KeaDhcp4Server {
	s := haDhcp4Server(2)
	s.Spec.HighAvailability.Mode = testHAModeHotStandby
	s.Spec.HighAvailability.Peers[1].Role = testRoleStandby
	return s
}

// A rolling update replaces the higher ordinal, and the other only once the
// new pod serves with its partner and holds the leases. Both modes.
func TestHARolloutStepsOnePodAtATime(t *testing.T) {
	for name, server := range map[string]*keav1alpha1.KeaDhcp4Server{testHAModeLB: haDhcp4Server(2), testHAModeHotStandby: hotStandbyServer()} {
		t.Run(name, func(t *testing.T) {
			w := newRolloutWorld(t, server)
			pod0, pod1 := w.uid(0), w.uid(1)
			// The new pod cannot fetch anything for now: it stays in waiting.
			w.link = false
			w.change(newLifetime(7200))

			// The template is stored with every pod behind the partition.
			w.reconcile()
			if p := w.partition(); p != 2 {
				t.Fatalf("partition right after the new template is %d, want 2", p)
			}
			w.syncStatefulSet()
			if w.uid(0) != pod0 || w.uid(1) != pod1 {
				t.Fatal("a pod was replaced before the pair was checked")
			}
			w.link = true
			w.settle()
			w.step()
			if w.partition() != 1 || w.uid(1) != "" || w.uid(0) != pod0 {
				t.Fatalf("after clearing the first pod: partition %d, pod 1 %q, pod 0 replaced %t", w.partition(), w.uid(1), w.uid(0) != pod0)
			}

			// The replacement comes up and cannot join: however often the
			// operator looks, the lease holder stays.
			w.link = false
			for i := 0; i < 20; i++ {
				w.now = w.now.Add(time.Hour)
				w.step()
				if w.uid(0) != pod0 {
					t.Fatalf("the lease holder was replaced while the replacement was in HA state %s", w.kea[w.podName(1)].state)
				}
			}
			if p := w.partition(); p != 1 {
				t.Fatalf("partition while the replacement joins is %d, want 1", p)
			}
			w.wantLeases(testLeases, 0)

			// It joins and fetches the leases: the other pod follows.
			w.link = true
			w.settle()
			w.wantLeases(testLeases, testLeases)
			w.steps(6)
			w.wantDone(pod0, pod1)
			if got := w.warnings(); len(got) != 1 || got[0] != harollout.ReasonReplacementNotJoined {
				t.Errorf("warnings %v, want one %s for the hours the replacement did not join", got, harollout.ReasonReplacementNotJoined)
			}
		})
	}
}

// A pair at rest is not asked anything and not listed.
func TestHARolloutAtRestAsksNothingForTheGate(t *testing.T) {
	w := newRolloutWorld(t, haDhcp4Server(2))
	before := w.execs
	w.steps(3)
	// The status collection asks each server once per reconcile.
	if got := w.execs - before; got != 3*2 {
		t.Errorf("%d execs in three reconciles of a pair at rest, want 6 (status only)", got)
	}
}

// The servers lose each other for as long as it takes while a rollout is
// under way. The replacement gives up waiting and serves alone, with an
// empty lease file. The lease holder is never replaced, the condition says
// what is wrong, and the rollout goes on when the replacement has joined
// and holds the leases.
func TestHARolloutProlongedCommunicationFailure(t *testing.T) {
	w := newRolloutWorld(t, haDhcp4Server(2))
	pod0 := w.uid(0)
	w.change(newLifetime(7200))
	w.steps(2)
	w.link = false
	w.steps(2)
	pod1 := w.uid(1)
	w.wantCondition(condFalse, harollout.ReasonReplacementNotJoined, "HA state waiting")

	w.elapse()
	w.step()
	if k := w.kea[w.podName(1)]; k.state != health.HAStatePartnerDown || k.leases != 0 {
		t.Fatalf("the isolated replacement is %+v, want serving alone without leases", k)
	}
	w.wantCondition(condTrue, harollout.ReasonReplacementIsolated,
		"empty lease database", "do not reach each other", resources.ApproveLeaseLossAnnotation+"="+w.sts().Annotations[resources.RolloutTemplateAnnotation])
	for i := 0; i < 50; i++ {
		w.now = w.now.Add(time.Hour)
		w.step()
	}
	if w.uid(0) != pod0 || w.uid(1) != pod1 || w.partition() != 1 {
		t.Fatalf("during the failure: pod 0 replaced %t, pod 1 replaced again %t, partition %d", w.uid(0) != pod0, w.uid(1) != pod1, w.partition())
	}
	w.wantLeases(testLeases, 0)
	if got := w.warnings(); len(got) != 1 || got[0] != harollout.ReasonReplacementIsolated {
		t.Errorf("warnings %v, want exactly one %s", got, harollout.ReasonReplacementIsolated)
	}

	// Communication returns. Kea puts the two back into the normal state,
	// and the replacement, which served alone, does not fetch anything: it
	// serves next to its partner with none of the leases.
	w.link = true
	w.steps(3)
	w.wantLeases(testLeases, 0)
	if w.uid(0) != pod0 {
		t.Fatal("the lease holder was replaced although the replacement holds no leases")
	}
	w.now = w.now.Add(rolloutWaitGrace + time.Second)
	w.step()
	w.wantCondition(condTrue, harollout.ReasonReplacementMissingLeases, "Delete pod "+w.podName(1))

	// What the condition asks for: the pod starts again and synchronizes.
	w.deleteReplacement()
	w.steps(8)
	w.wantDone(pod0, pod1)
}

// A change of the HA listener port, the TLS settings, the mode or the peers
// leaves old and new pods unable to synchronize. It is refused before any
// pod is replaced; correcting the resource clears it without a restart.
func TestHARolloutIncompatiblePeerChangeIsRefusedUpFront(t *testing.T) {
	port := int32(8111)
	changes := map[string]func(*keav1alpha1.KeaDhcp4Server){
		"listener port": func(s *keav1alpha1.KeaDhcp4Server) { s.Spec.HighAvailability.HTTPListenerPort = &port },
		"TLS": func(s *keav1alpha1.KeaDhcp4Server) {
			s.Spec.HighAvailability.TLS = &keav1alpha1.TLSConfig{SecretRef: corev1.LocalObjectReference{Name: "ha-tls"}}
		},
		"peer URL": func(s *keav1alpha1.KeaDhcp4Server) {
			s.Spec.HighAvailability.Peers[1].URL = "https://dhcp-1.example.test:8443/"
		},
		"mode": func(s *keav1alpha1.KeaDhcp4Server) {
			s.Spec.HighAvailability.Mode = testHAModeHotStandby
			s.Spec.HighAvailability.Peers[1].Role = testRoleStandby
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			w := newRolloutWorld(t, haDhcp4Server(2))
			pod0, pod1 := w.uid(0), w.uid(1)
			original := w.server().Spec.DeepCopy()
			execs := w.execs
			w.change(change)
			w.reconcile()
			w.syncStatefulSet()
			w.reconcile()
			w.wantCondition(condTrue, harollout.ReasonPeerSettingsChanged, w.podName(0), "previous settings", resources.ApproveLeaseLossAnnotation)
			// Refused on the settings alone: only the status collection ran.
			if got := w.execs - execs; got != 2*2 {
				t.Errorf("%d execs, want 4 (two status collections)", got)
			}
			for i := 0; i < 20; i++ {
				w.now = w.now.Add(time.Hour)
				w.elapse()
				w.step()
			}
			if w.uid(0) != pod0 || w.uid(1) != pod1 || w.partition() != 2 {
				t.Fatalf("pod 0 replaced %t, pod 1 replaced %t, partition %d", w.uid(0) != pod0, w.uid(1) != pod1, w.partition())
			}
			w.wantLeases(testLeases, testLeases)
			if got := w.warnings(); len(got) != 1 || got[0] != harollout.ReasonPeerSettingsChanged {
				t.Errorf("warnings %v, want exactly one %s", got, harollout.ReasonPeerSettingsChanged)
			}

			// Corrected: nothing is pending any more, and nothing restarted.
			w.change(func(s *keav1alpha1.KeaDhcp4Server) { s.Spec = *original })
			w.steps(3)
			if w.uid(0) != pod0 || w.uid(1) != pod1 {
				t.Fatal("correcting the resource replaced a pod")
			}
			w.wantCondition(condFalse, harollout.ReasonNoRollout)
			if p := w.partition(); p != 2 {
				t.Errorf("partition %d, want 2", p)
			}
		})
	}
}

// With lease synchronization turned off a new server reaches the normal HA
// state within seconds and holds nothing. The settings are refused before a
// pod is replaced. Should such a pod exist anyway, its lease count keeps
// the lease holder in place.
func TestHARolloutSynchronizationDisabled(t *testing.T) {
	off := false
	for name, change := range map[string]func(*keav1alpha1.KeaDhcp4Server){
		"sync-leases":        func(s *keav1alpha1.KeaDhcp4Server) { s.Spec.HighAvailability.SyncLeases = &off },
		"send-lease-updates": func(s *keav1alpha1.KeaDhcp4Server) { s.Spec.HighAvailability.SendLeaseUpdates = &off },
	} {
		t.Run(name+" refused up front", func(t *testing.T) {
			w := newRolloutWorld(t, haDhcp4Server(2))
			pod0, pod1 := w.uid(0), w.uid(1)
			w.change(change)
			w.steps(10)
			w.wantCondition(condTrue, harollout.ReasonReplicationDisabled, name+" is false")
			if w.uid(0) != pod0 || w.uid(1) != pod1 || w.partition() != 2 {
				t.Fatalf("pod 0 replaced %t, pod 1 replaced %t, partition %d", w.uid(0) != pod0, w.uid(1) != pod1, w.partition())
			}
			w.wantLeases(testLeases, testLeases)
			w.change(func(s *keav1alpha1.KeaDhcp4Server) {
				s.Spec.HighAvailability.SyncLeases, s.Spec.HighAvailability.SendLeaseUpdates = nil, nil
			})
			w.steps(3)
			w.wantCondition(condFalse, harollout.ReasonNoRollout)
			if w.uid(0) != pod0 || w.uid(1) != pod1 {
				t.Fatal("correcting the resource replaced a pod")
			}
		})
	}

	// The servers do not synchronize although the resource says they do
	// (a pair whose running configuration was changed by hand, say).
	t.Run("replacement joins without the leases", func(t *testing.T) {
		w := newRolloutWorld(t, haDhcp4Server(2))
		pod0 := w.uid(0)
		w.sync = false
		w.change(newLifetime(7200))
		w.steps(4)
		if k := w.kea[w.podName(1)]; k.state != testHAModeLB || k.leases != 0 {
			t.Fatalf("the replacement is %+v, want load-balancing without leases", k)
		}
		for i := 0; i < 20; i++ {
			w.now = w.now.Add(time.Hour)
			w.step()
		}
		if w.uid(0) != pod0 || w.partition() != 1 {
			t.Fatalf("pod 0 replaced %t, partition %d", w.uid(0) != pod0, w.partition())
		}
		w.wantCondition(condTrue, harollout.ReasonReplacementMissingLeases, "holds 0 leases", "holds 25")
		w.wantLeases(testLeases, 0)
	})

	t.Run("leases cannot be counted", func(t *testing.T) {
		w := newRolloutWorld(t, haDhcp4Server(2))
		pod0, pod1 := w.uid(0), w.uid(1)
		w.leaseCountFails = true
		w.change(newLifetime(7200))
		w.steps(6)
		if w.uid(0) != pod0 || w.uid(1) != pod1 {
			t.Fatal("a pod was replaced without a lease count")
		}
		w.wantCondition(condFalse, harollout.ReasonLeaseHolderNotConfirmed, "could not be counted")
		w.now = w.now.Add(rolloutWaitGrace + time.Second)
		w.step()
		w.wantCondition(condTrue, harollout.ReasonLeaseHolderNotConfirmed, "no answer to lease4-get-page")
		w.leaseCountFails = false
		w.steps(10)
		w.wantDone(pod0, pod1)
	})
}

// Where the operator cannot ask the servers, it has no evidence and clears
// nothing: pods it may not exec into, and pods of a release whose template
// had no probe control socket. The message says which, and the approval is
// the way through.
func TestHARolloutWithoutAWayToAskTheServers(t *testing.T) {
	for name, tc := range map[string]struct {
		hide func(w *rolloutWorld)
		says []string
	}{
		"exec denied": {says: []string{"not allowed to exec", "Nothing shows"}, hide: func(w *rolloutWorld) {
			for _, k := range w.kea {
				k.denied = true
			}
		}},
		// Their lease files would do, but the operator may not read them.
		"pods of an earlier release, exec denied": {says: []string{"before template revision 6", "could not be read from its configuration"},
			hide: func(w *rolloutWorld) {
				for _, p := range w.pods() {
					for i := range p.Spec.Containers {
						p.Spec.Containers[i].ReadinessProbe = nil
					}
					if err := w.c.Update(context.Background(), p); err != nil {
						t.Fatal(err)
					}
					w.kea[p.Name].legacy, w.kea[p.Name].denied = true, true
				}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newRolloutWorld(t, haDhcp4Server(2))
			pod0, pod1 := w.uid(0), w.uid(1)
			tc.hide(w)
			w.change(newLifetime(7200))
			w.steps(3)
			w.now = w.now.Add(rolloutWaitGrace + time.Second)
			for i := 0; i < 20; i++ {
				w.now = w.now.Add(time.Hour)
				w.step()
			}
			w.wantCondition(condTrue, harollout.ReasonLeaseHolderNotConfirmed, append(tc.says, resources.ApproveLeaseLossAnnotation)...)
			if w.uid(0) != pod0 || w.uid(1) != pod1 || w.partition() != 2 {
				t.Fatalf("pod 0 replaced %t, pod 1 replaced %t, partition %d", w.uid(0) != pod0, w.uid(1) != pod1, w.partition())
			}
			w.wantLeases(testLeases, testLeases)

			s := w.server()
			s.Annotations = map[string]string{resources.ApproveLeaseLossAnnotation: w.sts().Annotations[resources.RolloutTemplateAnnotation]}
			if err := w.c.Update(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			w.steps(8)
			if w.uid(0) == pod0 || w.uid(1) == pod1 {
				t.Fatal("the approved rollout did not replace both pods")
			}
			w.wantCondition(condFalse, harollout.ReasonNoRollout)
		})
	}
}

// The operator restarts at every point of a rollout. A new one knows
// nothing but what the StatefulSet says, and neither starts over nor skips
// ahead.
func TestHARolloutSurvivesOperatorRestarts(t *testing.T) {
	w := newRolloutWorld(t, haDhcp4Server(2))
	pod0, pod1 := w.uid(0), w.uid(1)
	w.change(newLifetime(7200))

	restart := func(what string, wantPartition int) {
		t.Helper()
		w.startOperator()
		w.reconcile()
		if p := w.partition(); p != wantPartition {
			t.Fatalf("partition after a restart %s is %d, want %d", what, p, wantPartition)
		}
	}
	w.reconcile()
	restart("right after the new template was stored", 2)
	w.syncStatefulSet()
	w.link = false
	w.settle()
	restart("while the pair is not in step before the first pod", 2)
	w.link = true
	w.settle()
	w.step()
	restart("with the first pod cleared and not yet deleted", 1)
	w.link = false
	w.steps(2)
	if w.uid(1) == pod1 || w.uid(0) != pod0 {
		t.Fatalf("pod 1 replaced %t, pod 0 replaced %t", w.uid(1) != pod1, w.uid(0) != pod0)
	}
	replacement := w.uid(1)
	for i := 0; i < 5; i++ {
		restart("while the replacement waits for its partner", 1)
		w.syncStatefulSet()
		w.settle()
	}
	w.elapse()
	restart("while the replacement serves alone", 1)
	w.wantCondition(condTrue, harollout.ReasonReplacementIsolated)
	if w.uid(0) != pod0 || w.uid(1) != replacement {
		t.Fatal("a restarted operator replaced a pod of a blocked rollout")
	}

	// The replacement starts again and joins; the operator restarts right
	// after clearing the lease holder, and again while the last pod joins.
	w.link = true
	w.deleteReplacement()
	w.step()
	w.reconcile()
	restart("with the second pod cleared and not yet deleted", 0)
	w.syncStatefulSet()
	w.settle()
	restart("while the last pod is being created", 0)
	w.steps(2)
	restart("after the last pod joined", 2)
	w.steps(2)
	w.wantDone(pod0, pod1)
}

// A change that breaks the new pod is stopped at the first pod. Correcting
// the resource replaces that pod again, not the one that holds the leases,
// and the rollout completes.
func TestHARolloutRecoversThroughCorrection(t *testing.T) {
	t.Run("replacement does not start", func(t *testing.T) {
		w := newRolloutWorld(t, haDhcp4Server(2))
		pod0, pod1 := w.uid(0), w.uid(1)
		w.change(newLifetime(7200))
		w.steps(3)
		broken := w.uid(1)
		w.kea[w.podName(1)].crash = testCrashLoop
		w.settle()
		w.steps(3)
		w.wantCondition(condFalse, harollout.ReasonReplacementNotJoined, testCrashLoop)
		w.now = w.now.Add(rolloutWaitGrace + time.Second)
		w.steps(20)
		w.wantCondition(condTrue, harollout.ReasonReplacementNotJoined, testCrashLoop, "keep serving")
		if w.uid(0) != pod0 || w.uid(1) != broken || broken == pod1 {
			t.Fatal("the blocked rollout did not stay at the first pod")
		}

		w.change(newLifetime(5400))
		w.steps(3)
		if w.uid(1) == broken || w.uid(0) != pod0 {
			t.Fatalf("after the correction: broken pod replaced %t, lease holder replaced %t", w.uid(1) != broken, w.uid(0) != pod0)
		}
		w.steps(8)
		w.wantDone(pod0, pod1)
	})

	// The replacement serves alone with an empty lease file, cut off from
	// its partner; the correction is to go back to the previous spec. The
	// lease holder never restarts.
	t.Run("isolated replacement, change withdrawn", func(t *testing.T) {
		w := newRolloutWorld(t, haDhcp4Server(2))
		pod0 := w.uid(0)
		original := w.server().Spec.DeepCopy()
		w.change(newLifetime(7200))
		w.steps(2)
		w.link = false
		w.steps(2)
		w.elapse()
		w.step()
		isolated := w.uid(1)
		w.wantCondition(condTrue, harollout.ReasonReplacementIsolated)

		w.link = true
		w.change(func(s *keav1alpha1.KeaDhcp4Server) { s.Spec = *original })
		// The isolated pod and its partner are in the normal state again by
		// now, the replacement still without leases.
		w.steps(8)
		if w.uid(0) != pod0 {
			t.Fatal("withdrawing the change replaced the lease holder")
		}
		if w.uid(1) == isolated {
			t.Fatal("the isolated replacement was not replaced")
		}
		sts := w.sts()
		if sts.Status.CurrentRevision != sts.Status.UpdateRevision || w.partition() != 2 {
			t.Errorf("not settled: partition %d, status %+v", w.partition(), sts.Status)
		}
		w.wantCondition(condFalse, harollout.ReasonNoRollout)
		w.wantLeases(testLeases, testLeases)
	})
}

// A second change arrives while the last pod of a rollout is joining. The
// pod that holds the leases is then the one replaced first, and the new
// template must not take it before the other has the leases.
func TestHARolloutSecondChangeDuringTheLastStep(t *testing.T) {
	w := newRolloutWorld(t, haDhcp4Server(2))
	w.change(newLifetime(7200))
	w.steps(4)
	if p := w.partition(); p != 0 {
		t.Fatalf("partition %d, want 0 with the second pod cleared", p)
	}
	// Pod 0 has just been recreated and cannot join yet.
	w.link = false
	w.steps(2)
	if k := w.kea[w.podName(0)]; k == nil || !k.fresh || k.leases != 0 {
		t.Fatalf("pod 0 is %+v, want a new pod without leases", k)
	}
	holder := w.uid(1)

	w.change(newLifetime(5400))
	for i := 0; i < 20; i++ {
		w.step()
		if w.uid(1) != holder {
			t.Fatal("the second change replaced the only pod that holds the leases")
		}
	}
	w.wantLeases(0, testLeases)
	w.link = true
	w.steps(12)
	sts := w.sts()
	if sts.Status.CurrentRevision != sts.Status.UpdateRevision || w.partition() != 2 || w.uid(1) == holder {
		t.Fatalf("the second rollout did not complete: partition %d, status %+v", w.partition(), sts.Status)
	}
	w.wantLeases(testLeases, testLeases)
}

// The approval lets a blocked rollout go on as a plain rolling update, for
// the pod template it names only.
func TestHARolloutApprovalWaivesTheProtection(t *testing.T) {
	off := false
	w := newRolloutWorld(t, haDhcp4Server(2))
	pod0, pod1 := w.uid(0), w.uid(1)
	w.change(func(s *keav1alpha1.KeaDhcp4Server) { s.Spec.HighAvailability.SyncLeases = &off })
	w.steps(3)
	w.wantCondition(condTrue, harollout.ReasonReplicationDisabled)
	token := w.sts().Annotations[resources.RolloutTemplateAnnotation]

	annotate := func(value string) {
		s := w.server()
		s.Annotations = map[string]string{resources.ApproveLeaseLossAnnotation: value}
		if err := w.c.Update(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
	annotate("yes")
	w.steps(5)
	if w.uid(0) != pod0 || w.uid(1) != pod1 {
		t.Fatal("an approval that does not name the pod template replaced a pod")
	}
	annotate(token)
	w.sync = false
	w.steps(8)
	if w.uid(0) == pod0 || w.uid(1) == pod1 {
		t.Fatal("the approved rollout did not replace both pods")
	}
	w.wantCondition(condFalse, harollout.ReasonNoRollout)

	// The next change is a different pod template: protected again.
	pod0, pod1 = w.uid(0), w.uid(1)
	w.change(newLifetime(7200))
	w.steps(6)
	if w.uid(0) != pod0 || w.uid(1) != pod1 {
		t.Fatal("an approval for an earlier pod template waived the protection of a later one")
	}
	w.wantCondition(condTrue, harollout.ReasonReplicationDisabled)
}

// The operator steps only pairs whose pods are each other's only copy of
// the leases, and whose two servers it can see.
func TestHARolloutOnlyStepsPairsThatNeedIt(t *testing.T) {
	ctx := context.Background()
	stepped := func(t *testing.T, server *keav1alpha1.KeaDhcp4Server, exec bool, objs ...client.Object) (*appsv1.StatefulSet, *keav1alpha1.KeaDhcp4Server) {
		t.Helper()
		r, c := newDhcp4Reconciler(t, nil, append(objs, server)...)
		if exec {
			r.Exec = &fakeExec{results: map[string]execResult{}}
		}
		for i := 0; i < 2; i++ {
			if err := reconcileDhcp4(r); err != nil {
				t.Fatal(err)
			}
		}
		sts := &appsv1.StatefulSet{}
		if err := c.Get(ctx, types.NamespacedName{Name: resources.StatefulSetName(testDhcp4CR, testComponent4), Namespace: testNamespaceDefault}, sts); err != nil {
			t.Fatal(err)
		}
		return sts, getDhcp4(t, c)
	}
	t.Run("memfile pair", func(t *testing.T) {
		sts, s := stepped(t, haDhcp4Server(2), true)
		if ru := sts.Spec.UpdateStrategy.RollingUpdate; ru == nil || ru.Partition == nil || *ru.Partition != 2 {
			t.Errorf("update strategy %+v, want a partition of 2", sts.Spec.UpdateStrategy)
		}
		if conditionOf(s, keav1alpha1.ConditionTypeRolloutBlocked) == nil {
			t.Error("no RolloutBlocked condition")
		}
	})
	plain := func(t *testing.T, sts *appsv1.StatefulSet, s *keav1alpha1.KeaDhcp4Server) {
		t.Helper()
		if ru := sts.Spec.UpdateStrategy.RollingUpdate; ru != nil && ru.Partition != nil && *ru.Partition != 0 {
			t.Errorf("partition %d on a workload the operator does not step", *ru.Partition)
		}
		if c := conditionOf(s, keav1alpha1.ConditionTypeRolloutBlocked); c != nil {
			t.Errorf("RolloutBlocked reported: %+v", c)
		}
		if sts.Annotations[resources.RolloutTemplateAnnotation] == "" || sts.Spec.Template.Annotations[resources.HAPeerSettingsAnnotation] == "" {
			t.Error("the StatefulSet does not record its pod template and peer settings")
		}
	}
	t.Run("leases on persistent volumes", func(t *testing.T) {
		server := haDhcp4Server(2)
		server.Spec.LeaseStorage = &keav1alpha1.LeaseStorage{Type: keav1alpha1.LeaseStorageClaimTemplate}
		sts, s := stepped(t, server, true)
		plain(t, sts, s)
	})
	t.Run("partner outside the StatefulSet", func(t *testing.T) {
		server := haDhcp4Server(1)
		server.Spec.HighAvailability.Peers[1].URL = "http://192.0.2.9:8000/"
		sts, s := stepped(t, server, true)
		plain(t, sts, s)
	})
	t.Run("no way to ask the servers", func(t *testing.T) {
		sts, s := stepped(t, haDhcp4Server(2), false)
		plain(t, sts, s)
	})
}

func TestActivePair(t *testing.T) {
	peers := func(roles ...string) *keav1alpha1.HAConfig {
		ha := &keav1alpha1.HAConfig{}
		for i, r := range roles {
			ha.Peers = append(ha.Peers, keav1alpha1.HAPeer{Name: fmt.Sprintf("s%d", i), Role: r})
		}
		return ha
	}
	for _, tc := range []struct {
		name     string
		ha       *keav1alpha1.HAConfig
		replicas int32
		want     []bool
	}{
		{"pair", peers(testRolePrimary, testRoleSecond), 2, []bool{true, true}},
		{"pair and backup", peers(testRolePrimary, testRoleStandby, roleBackup), 3, []bool{true, true, false}},
		{"backup between", peers(testRolePrimary, roleBackup, testRoleSecond), 3, []bool{true, false, true}},
		{"partner elsewhere", peers(testRolePrimary, testRoleSecond), 1, nil},
		{"partner is the backup ordinal only", peers(testRolePrimary, roleBackup, testRoleSecond), 2, nil},
		{"more replicas than peers", peers(testRolePrimary, testRoleSecond), 3, nil},
		{"no HA", nil, 2, nil},
	} {
		got, ok := activePair(tc.ha, tc.replicas)
		if ok != (tc.want != nil) || (ok && !reflect.DeepEqual(got, tc.want)) {
			t.Errorf("%s: activePair = %v, %t, want %v", tc.name, got, ok, tc.want)
		}
	}
}

func TestHAPeerSettings(t *testing.T) {
	base := func() *keav1alpha1.HAConfig {
		return &keav1alpha1.HAConfig{Mode: testHAModeLB, Peers: []keav1alpha1.HAPeer{
			{Name: "a", URL: "http://a:8000/", Role: testRolePrimary}, {Name: "b", URL: "http://b:8000/", Role: testRoleSecond}}}
	}
	same := map[string]func(*keav1alpha1.HAConfig){
		"heartbeat": func(ha *keav1alpha1.HAConfig) { d := int32(2000); ha.HeartbeatDelay = &d },
		"address":   func(ha *keav1alpha1.HAConfig) { ha.Peers[0].Address = "192.0.2.5" },
		"this":      func(ha *keav1alpha1.HAConfig) { ha.ThisServerName = "b" },
	}
	differs := map[string]func(*keav1alpha1.HAConfig){
		"mode":   func(ha *keav1alpha1.HAConfig) { ha.Mode = testHAModeHotStandby },
		"url":    func(ha *keav1alpha1.HAConfig) { ha.Peers[1].URL = "http://b:8001/" },
		"scheme": func(ha *keav1alpha1.HAConfig) { ha.Peers[1].URL = "https://b:8000/" },
		"peer":   func(ha *keav1alpha1.HAConfig) { ha.Peers[1].Name = "c" },
		"role":   func(ha *keav1alpha1.HAConfig) { ha.Peers[1].Role = testRoleStandby },
		"TLS": func(ha *keav1alpha1.HAConfig) {
			ha.TLS = &keav1alpha1.TLSConfig{SecretRef: corev1.LocalObjectReference{Name: "x"}}
		},
		"extra peer": func(ha *keav1alpha1.HAConfig) {
			ha.Peers = append(ha.Peers, keav1alpha1.HAPeer{Name: "c", Role: roleBackup})
		},
		"client cert": func(ha *keav1alpha1.HAConfig) { y := true; ha.TLS = &keav1alpha1.TLSConfig{CertRequired: &y} },
	}
	want := haPeerSettings(base())
	for name, change := range same {
		ha := base()
		change(ha)
		if got := haPeerSettings(ha); got != want {
			t.Errorf("%s changes the peer settings", name)
		}
	}
	for name, change := range differs {
		ha := base()
		change(ha)
		if got := haPeerSettings(ha); got == want {
			t.Errorf("%s does not change the peer settings", name)
		}
	}
}

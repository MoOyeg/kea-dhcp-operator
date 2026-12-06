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
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

const (
	testCrashLoop = "CrashLoopBackOff"
	testAppsV1    = "apps/v1"
)

// keaRejectionLog is the end of the log of Kea 3.0.2 refusing a pool outside
// its subnet, as the container's termination message carries it.
const keaRejectionLog = `2026-12-06 21:52:26.748 ERROR [kea-dhcp4.dhcp4/1.140598350074592] DHCP4_CONFIG_LOAD_FAIL configuration error using file: /etc/kea/kea-dhcp4.conf, reason: subnet configuration failed: a pool of type V4, with the following address range: 10.99.0.10-10.99.0.20 does not match the prefix of a subnet: 10.88.0.0/16 to which it is being added (/etc/kea/kea-dhcp4.conf:3:12)
2026-12-06 21:52:26.748 ERROR [kea-dhcp4.dhcp4/1.140598350074592] DHCP4_INIT_FAIL failed to initialize Kea server: configuration error using file '/etc/kea/kea-dhcp4.conf': subnet configuration failed: a pool of type V4, with the following address range: 10.99.0.10-10.99.0.20 does not match the prefix of a subnet: 10.88.0.0/16 to which it is being added (/etc/kea/kea-dhcp4.conf:3:12)
`

const keaRejectionReason = "DHCP4_INIT_FAIL failed to initialize Kea server: configuration error using file '/etc/kea/kea-dhcp4.conf': " +
	"subnet configuration failed: a pool of type V4, with the following address range: 10.99.0.10-10.99.0.20 does not match the prefix"

func TestKeaDiagnostic(t *testing.T) {
	cases := []struct{ name, log, want, notWant string }{
		{name: "last error line, without its prefix", log: keaRejectionLog, want: keaRejectionReason, notWant: "21:52:26"},
		{name: "fatal line", log: "2026-12-06 10:00:00.000 INFO  [kea-dhcp4.dhcp4/1.1] DHCP4_STARTING starting\n" +
			"2026-12-06 10:00:00.001 FATAL [kea-dhcp4.dhcp4/1.1] DHCP4_SERVER_FAILED server failed: boom\n" +
			"2026-12-06 10:00:00.002 INFO  [kea-dhcp4.dhcp4/1.1] DHCP4_SHUTDOWN server shutdown\n",
			want: "DHCP4_SERVER_FAILED server failed: boom"},
		{name: "no Kea line: the last line", log: "sh: kea-dhcp4: not found\n\n", want: "sh: kea-dhcp4: not found"},
		{name: "credentials masked", log: `2026-12-06 10:00:00.001 ERROR [kea-dhcp4.dhcpsrv/1.1] DHCPSRV_X failed: host=db name=kea password=hunter2 user=kea, "password": "hunter3", token=abc`,
			want: `password=***** user=kea, "password": "*****", token=*****`, notWant: "hunter"},
		{name: "empty", log: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := keaDiagnostic(tc.log)
			if !strings.Contains(got, tc.want) || (tc.want == "" && got != "") {
				t.Errorf("keaDiagnostic = %q, want it to contain %q", got, tc.want)
			}
			if tc.notWant != "" && strings.Contains(got, tc.notWant) {
				t.Errorf("keaDiagnostic = %q contains %q", got, tc.notWant)
			}
		})
	}
	if got := keaDiagnostic(strings.Repeat("x", 2000)); len(got) > maxKeaDiagnostic+3 {
		t.Errorf("keaDiagnostic is not bounded: %d bytes", len(got))
	}
}

// Pod states as the kubelet reports them.
type podState int

const (
	podStarting podState = iota // running, not ready yet
	podServing                  // running and ready
	podRejected                 // Kea exits with keaRejectionLog, CrashLoopBackOff
)

func setPodState(p *corev1.Pod, component string, st podState) {
	cs := corev1.ContainerStatus{Name: component, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	ready := corev1.ConditionFalse
	switch st {
	case podServing:
		cs.Ready, ready = true, corev1.ConditionTrue
	case podRejected:
		cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: testCrashLoop}}
		cs.LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 1, Reason: "Error", Message: keaRejectionLog}}
		cs.RestartCount = 4
	}
	p.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{cs},
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}}
}

// stsPod is a pod of testStatefulSet on the given revision.
func stsPod(sts *appsv1.StatefulSet, ordinal string, rev string, st podState) *corev1.Pod {
	p := keaPod("hs-dhcp4-"+ordinal, sts, kindStatefulSet, true)
	p.Labels[appsv1.ControllerRevisionHashLabelKey] = rev
	setPodState(p, testHComp, st)
	return p
}

// HA (StatefulSet): the StatefulSet rolls the highest ordinal first, and
// stops there when its pod fails. The other pod keeps serving the earlier
// revision throughout, and its readiness never stands for the latest one.
func TestConfigAppliedStatefulSetRollout(t *testing.T) {
	const r1, r2, r3 = "hs-dhcp4-r1", "hs-dhcp4-r2", "hs-dhcp4-r3"
	answer := statusGetJSON("", haJSON("server1", "hot-standby", "server2", "hot-standby", false, 1))
	cases := []struct {
		name         string
		update       string
		lagging      bool
		pods         func(sts *appsv1.StatefulSet) []*corev1.Pod
		ready        int32
		want, reason string
		inMsg        []string
	}{
		{name: "healthy rollout: progressing", update: r2, ready: 1,
			pods: func(s *appsv1.StatefulSet) []*corev1.Pod {
				return []*corev1.Pod{stsPod(s, "0", r1, podServing), stsPod(s, "1", r2, podStarting)}
			},
			want: condFalse, reason: reasonRevisionProgressing,
			inMsg: []string{"0/2 replicas run StatefulSet revision " + r2, "starting: hs-dhcp4-1", "still serving: hs-dhcp4-0"}},
		{name: "template not picked up yet: an old ready pod is not the latest revision", update: r1, lagging: true, ready: 2,
			pods: func(s *appsv1.StatefulSet) []*corev1.Pod {
				return []*corev1.Pod{stsPod(s, "0", r1, podServing), stsPod(s, "1", r1, podServing)}
			},
			want: condFalse, reason: reasonRevisionProgressing, inMsg: []string{"Waiting for the StatefulSet controller"}},
		{name: "Kea rejects the revision: failed, the old pod serves", update: r2, ready: 1,
			pods: func(s *appsv1.StatefulSet) []*corev1.Pod {
				return []*corev1.Pod{stsPod(s, "0", r1, podServing), stsPod(s, "1", r2, podRejected)}
			},
			want: condFalse, reason: reasonRevisionFailed,
			inMsg: []string{"StatefulSet revision " + r2 + " failed to start", "hs-dhcp4-1: the dhcp4 container exited with code 1 (4 restarts)",
				keaRejectionReason, "still serving: hs-dhcp4-0"}},
		{name: "corrected revision: the earlier failure does not carry over", update: r3, ready: 1,
			pods: func(s *appsv1.StatefulSet) []*corev1.Pod {
				return []*corev1.Pod{stsPod(s, "0", r1, podServing), stsPod(s, "1", r3, podServing)}
			},
			want: condFalse, reason: reasonRevisionProgressing, inMsg: []string{"1/2 replicas run StatefulSet revision " + r3}},
		{name: "corrected revision: applied", update: r3, ready: 2,
			pods: func(s *appsv1.StatefulSet) []*corev1.Pod {
				return []*corev1.Pod{stsPod(s, "0", r3, podServing), stsPod(s, "1", r3, podServing)}
			},
			want: condTrue, reason: reasonRevisionApplied, inMsg: []string{"All 2 replicas run StatefulSet revision " + r3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sts := testStatefulSet()
			sts.Generation, sts.Status.ObservedGeneration = 3, 3
			if tc.lagging {
				// The StatefulSet controller has not seen the latest template.
				sts.Status.ObservedGeneration = 2
			}
			sts.Status.UpdateRevision, sts.Status.CurrentRevision = tc.update, r1
			objs := []client.Object{sts}
			results := map[string]execResult{}
			for _, p := range tc.pods(sts) {
				objs = append(objs, p)
				results[p.Name] = execResult{out: answer}
			}
			r := report(collector(t, &fakeExec{results: results}, objs...), sts, true, tc.ready, 2)

			applied := r.cond(t, keav1alpha1.ConditionTypeConfigApplied)
			if applied.Status != tc.want || applied.Reason != tc.reason || applied.ObservedGeneration != 1 {
				t.Errorf("ConfigurationApplied = %+v, want %s/%s for generation 1", applied, tc.want, tc.reason)
			}
			for _, s := range tc.inMsg {
				if !strings.Contains(applied.Message, s) {
					t.Errorf("message %q does not contain %q", applied.Message, s)
				}
			}
			if tc.want != condTrue && r.recheck != statusPollInterval {
				t.Errorf("recheck = %v while the revision is not applied", r.recheck)
			}
			// HA keeps reporting on the pods that serve.
			if ha := r.cond(t, keav1alpha1.ConditionTypeHADegraded); ha.Status != condFalse {
				t.Errorf("HADegraded = %+v", ha)
			}
		})
	}
}

// Cases the rollouts below do not reach.
func TestConfigAppliedEdgeCases(t *testing.T) {
	deploy := func(rev string, gen, observed int64) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "d", Generation: gen,
			Annotations: map[string]string{deploymentRevisionAnnotation: rev}},
			Status: appsv1.DeploymentStatus{ObservedGeneration: observed}}
	}
	pod := func(st podState, mutate func(*corev1.Pod)) rolloutPod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "new"}}
		setPodState(p, testHComp, st)
		if mutate != nil {
			mutate(p)
		}
		return rolloutPod{pod: p, latest: true}
	}
	deadline := deploy("2", 2, 2)
	deadline.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
		Reason: reasonProgressDeadlineExceeded, Message: `ReplicaSet "d-7c9" has timed out progressing.`}}

	cases := []struct {
		name         string
		workload     client.Object
		pods         []rolloutPod
		desired      int32
		want, reason string
		inMsg        string
	}{
		{name: "no workload yet", desired: 1, want: condFalse, reason: reasonRevisionProgressing, inMsg: "not been created"},
		{name: "the Deployment controller lags", workload: deploy("1", 3, 2), pods: []rolloutPod{pod(podServing, nil)},
			desired: 1, want: condFalse, reason: reasonRevisionProgressing, inMsg: "Waiting for the Deployment controller"},
		{name: "image cannot be pulled", workload: deploy("2", 2, 2), desired: 1, want: condFalse, reason: reasonRevisionFailed,
			pods: []rolloutPod{pod(podStarting, func(p *corev1.Pod) {
				p.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason: "ImagePullBackOff", Message: "Back-off pulling image"}}
			})}, inMsg: "cannot start (ImagePullBackOff): Back-off pulling image"},
		{name: "init container fails", workload: deploy("2", 2, 2), desired: 1, want: condFalse, reason: reasonRevisionFailed,
			pods: []rolloutPod{pod(podStarting, func(p *corev1.Pod) {
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "config-selector",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: testCrashLoop}},
					LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1, Message: "no configuration for ordinal 2"}}}}
			})}, inMsg: "config-selector container exited with code 1: no configuration for ordinal 2"},
		{name: "progress deadline exceeded", workload: deadline, pods: []rolloutPod{pod(podStarting, nil)}, desired: 1,
			want: condFalse, reason: reasonRevisionFailed, inMsg: "has timed out progressing"},
		{name: "a ready Kea that restarted once is applied", workload: deploy("2", 2, 2), desired: 1, want: condTrue,
			reason: reasonRevisionApplied, pods: []rolloutPod{pod(podServing, func(p *corev1.Pod) {
				p.Status.ContainerStatuses[0].RestartCount = 1
				p.Status.ContainerStatuses[0].LastTerminationState = corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}
			})}},
		{name: "scaled to zero", workload: deploy("2", 2, 2), desired: 0, want: condTrue, reason: reasonRevisionApplied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var workload client.Object
			if tc.workload != nil {
				workload = tc.workload
			}
			status, reason, msg := configAppliedCondition(workload, tc.pods, tc.desired, testHComp)
			if status != tc.want || reason != tc.reason || !strings.Contains(msg, tc.inMsg) {
				t.Errorf("got %s/%s %q, want %s/%s containing %q", status, reason, msg, tc.want, tc.reason, tc.inMsg)
			}
		})
	}
}

// fakeDeploymentController plays the Deployment controller and the kubelet
// for one standalone server: the operator's reconcile only writes the
// Deployment.
type fakeDeploymentController struct {
	t                 *testing.T
	c                 client.Client
	crName, component string
	exec              *fakeExec
	replicaSets       int
	readyPods         map[string]bool
}

// generations sets metadata.generation on Deployment writes as the API
// server does: 1 on create, one more on an update that changes the spec.
func generations() interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok {
				obj.SetGeneration(1)
				obj.SetUID(types.UID("uid-" + obj.GetName()))
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if dep, ok := obj.(*appsv1.Deployment); ok {
				var old appsv1.Deployment
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &old); err != nil {
					return err
				}
				dep.Generation = old.Generation
				if !equality.Semantic.DeepEqual(old.Spec, dep.Spec) {
					dep.Generation++
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	}
}

func (d *fakeDeploymentController) key() types.NamespacedName {
	return types.NamespacedName{Name: resources.DeploymentName(d.crName, d.component), Namespace: testNamespaceDefault}
}

func (d *fakeDeploymentController) get() *appsv1.Deployment {
	d.t.Helper()
	var dep appsv1.Deployment
	if err := d.c.Get(context.Background(), d.key(), &dep); err != nil {
		d.t.Fatal(err)
	}
	return &dep
}

// rollOut creates the ReplicaSet of the current template, records its
// revision on the Deployment, and starts its pod in the given state. The
// pods of earlier ReplicaSets stay; the last one that served keeps serving.
func (d *fakeDeploymentController) rollOut(podName string, st podState) {
	d.t.Helper()
	ctx := context.Background()
	dep := d.get()
	d.replicaSets++
	rev := strconv.Itoa(d.replicaSets)
	t1 := true
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: dep.Name + "-rs" + rev, Namespace: testNamespaceDefault,
		UID: types.UID("uid-rs" + rev), Annotations: map[string]string{deploymentRevisionAnnotation: rev},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: testAppsV1, Kind: kindDeployment, Name: dep.Name, UID: dep.UID, Controller: &t1}}}}
	if err := d.c.Create(ctx, rs); err != nil {
		d.t.Fatal(err)
	}
	if dep.Annotations == nil {
		dep.Annotations = map[string]string{}
	}
	dep.Annotations[deploymentRevisionAnnotation] = rev
	if err := d.c.Update(ctx, dep); err != nil {
		d.t.Fatal(err)
	}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: testNamespaceDefault,
		Labels:          resources.CommonLabels(d.crName, d.component),
		OwnerReferences: []metav1.OwnerReference{{APIVersion: testAppsV1, Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &t1}}}}
	if err := d.c.Create(ctx, p); err != nil {
		d.t.Fatal(err)
	}
	d.exec.results[podName] = execResult{out: statusGetJSON("", "")}
	d.setPod(podName, st)
}

// setPod changes a pod's state, as the kubelet would.
func (d *fakeDeploymentController) setPod(name string, st podState) {
	d.t.Helper()
	var p corev1.Pod
	if err := d.c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: testNamespaceDefault}, &p); err != nil {
		d.t.Fatal(err)
	}
	setPodState(&p, d.component, st)
	if err := d.c.Status().Update(context.Background(), &p); err != nil {
		d.t.Fatal(err)
	}
	d.readyPods[name] = st == podServing
	d.syncStatus()
}

// scaleDown removes the pods of earlier ReplicaSets once the latest one is
// ready, as the Deployment controller does.
func (d *fakeDeploymentController) scaleDown(names ...string) {
	d.t.Helper()
	for _, n := range names {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: testNamespaceDefault}}
		if err := d.c.Delete(context.Background(), p); err != nil {
			d.t.Fatal(err)
		}
		delete(d.readyPods, n)
	}
	d.syncStatus()
}

// syncStatus catches the Deployment's status up with its generation and its
// ready pods.
func (d *fakeDeploymentController) syncStatus() {
	d.t.Helper()
	dep := d.get()
	dep.Status.ObservedGeneration = dep.Generation
	dep.Status.ReadyReplicas = 0
	for _, ready := range d.readyPods {
		if ready {
			dep.Status.ReadyReplicas++
		}
	}
	if err := d.c.Status().Update(context.Background(), dep); err != nil {
		d.t.Fatal(err)
	}
}

// The regression seen on cluster2: a configuration the operator renders but
// Kea rejects. The pod of the previous revision serves throughout; Ready
// follows it, and ConfigurationApplied follows the latest revision, for the
// generation it describes. DHCPv4 and DHCPv6 share the code path.
func TestConfigAppliedDeploymentRollout(t *testing.T) {
	type server struct {
		obj        client.Object
		conds      func() []keav1alpha1.ConditionStatus
		breakIt    func()
		fixIt      func()
		reconciler func(c client.Client, ex PodExecutor) interface {
			Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
		}
		component string
	}
	life := testValidLife
	v4 := &keav1alpha1.KeaDhcp4Server{
		ObjectMeta: metav1.ObjectMeta{Name: "applied4", Namespace: testNamespaceDefault, UID: "uid-applied4", Generation: 1},
		Spec: keav1alpha1.KeaDhcp4ServerSpec{
			InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{testIfaceEth0}},
			ValidLifetime:    &life,
			Subnet4: []keav1alpha1.Subnet4{{ID: 1, Subnet: "192.0.2.0/24",
				Pools: []keav1alpha1.Pool4{{Pool: "192.0.2.10 - 192.0.2.100"}}}},
		},
	}
	v6 := &keav1alpha1.KeaDhcp6Server{
		ObjectMeta: metav1.ObjectMeta{Name: "applied6", Namespace: testNamespaceDefault, UID: "uid-applied6", Generation: 1},
		Spec: keav1alpha1.KeaDhcp6ServerSpec{
			InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{testIfaceEth0}},
			ValidLifetime:    &life,
			Subnet6: []keav1alpha1.Subnet6{{ID: 1, Subnet: "2001:db8:1::/64",
				Pools: []keav1alpha1.Pool6{{Pool: "2001:db8:1::10 - 2001:db8:1::ff"}}}},
		},
	}
	servers := map[string]server{
		resources.ComponentDhcp4: {obj: v4, conds: func() []keav1alpha1.ConditionStatus { return v4.Status.Conditions },
			// The operator renders a pool outside its subnet; Kea rejects it.
			breakIt:   func() { v4.Spec.Subnet4[0].Pools[0].Pool = "10.99.0.10 - 10.99.0.20" },
			fixIt:     func() { v4.Spec.Subnet4[0].Pools[0].Pool = "192.0.2.10 - 192.0.2.120" },
			component: resources.ComponentDhcp4,
			reconciler: func(c client.Client, ex PodExecutor) interface {
				Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
			} {
				return &KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100), Exec: ex}
			}},
		resources.ComponentDhcp6: {obj: v6, conds: func() []keav1alpha1.ConditionStatus { return v6.Status.Conditions },
			breakIt:   func() { v6.Spec.Subnet6[0].Pools[0].Pool = "2001:db8:99::10 - 2001:db8:99::ff" },
			fixIt:     func() { v6.Spec.Subnet6[0].Pools[0].Pool = "2001:db8:1::10 - 2001:db8:1::1ff" },
			component: resources.ComponentDhcp6,
			reconciler: func(c client.Client, ex PodExecutor) interface {
				Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
			} {
				return &KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100), Exec: ex}
			}},
	}

	for name, s := range servers {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
				WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}, &keav1alpha1.KeaDhcp6Server{}, &appsv1.Deployment{}).
				WithObjects(s.obj).WithInterceptorFuncs(generations()).Build()
			ex := &fakeExec{results: map[string]execResult{}}
			rec := s.reconciler(c, ex)
			d := &fakeDeploymentController{t: t, c: c, crName: s.obj.GetName(), component: s.component, exec: ex, readyPods: map[string]bool{}}

			reconcile := func() ctrl.Result {
				t.Helper()
				res, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s.obj)})
				if err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				if err := c.Get(ctx, client.ObjectKeyFromObject(s.obj), s.obj); err != nil {
					t.Fatal(err)
				}
				return res
			}
			expect := func(step string, res ctrl.Result, gen int64, applied, reason, readyStatus string, inMsg ...string) {
				t.Helper()
				a := findCondition(s.conds(), keav1alpha1.ConditionTypeConfigApplied)
				if a == nil || a.Status != applied || a.Reason != reason || a.ObservedGeneration != gen {
					t.Fatalf("%s: ConfigurationApplied = %+v, want %s/%s for generation %d", step, a, applied, reason, gen)
				}
				for _, m := range inMsg {
					if !strings.Contains(a.Message, m) {
						t.Errorf("%s: ConfigurationApplied message %q does not contain %q", step, a.Message, m)
					}
				}
				if r := findCondition(s.conds(), keav1alpha1.ConditionTypeReady); r == nil || r.Status != readyStatus {
					t.Errorf("%s: Ready = %+v, want %s", step, r, readyStatus)
				}
				if cv := findCondition(s.conds(), keav1alpha1.ConditionTypeConfigValid); cv == nil || cv.Status != condTrue {
					t.Errorf("%s: ConfigurationValid = %+v; the operator accepts every configuration here", step, cv)
				}
				if applied != condTrue && res.RequeueAfter != statusPollInterval {
					t.Errorf("%s: requeue after %v, want %v while the revision is not applied", step, res.RequeueAfter, statusPollInterval)
				}
			}
			updateSpec := func(change func()) {
				t.Helper()
				change()
				s.obj.SetGeneration(s.obj.GetGeneration() + 1)
				if err := c.Update(ctx, s.obj); err != nil {
					t.Fatal(err)
				}
			}

			// Generation 1 rolls out and serves.
			expect("created", reconcile(), 1, condFalse, reasonRevisionProgressing, condFalse, "Waiting for the Deployment controller")
			d.rollOut("old", podStarting)
			expect("first rollout", reconcile(), 1, condFalse, reasonRevisionProgressing, condFalse, "0/1 replicas run Deployment revision 1")
			d.setPod("old", podServing)
			expect("first rollout done", reconcile(), 1, condTrue, reasonRevisionApplied, condTrue, "All 1 replicas run Deployment revision 1")

			// Generation 2: Kea rejects it. Until the Deployment controller
			// creates the new ReplicaSet, the serving pod is still the latest
			// revision as far as the Deployment says, and must not make
			// generation 2 look applied.
			updateSpec(s.breakIt)
			expect("rejected, not picked up yet", reconcile(), 2, condFalse, reasonRevisionProgressing, condTrue,
				"Waiting for the Deployment controller")
			d.rollOut("rejected", podRejected)
			res := reconcile()
			expect("rejected", res, 2, condFalse, reasonRevisionFailed, condTrue,
				"Deployment revision 2 failed to start", "rejected: the "+s.component+" container exited with code 1 (4 restarts)",
				keaRejectionReason, "still serving: old")
			if r := findCondition(s.conds(), keav1alpha1.ConditionTypeReady); r.Reason != reasonDeploymentReady {
				t.Errorf("rejected: Ready = %+v, want True/%s from the serving pod", r, reasonDeploymentReady)
			}

			// Generation 3 corrects it: progressing while its pod starts,
			// with the rejected pod still around, then applied.
			updateSpec(s.fixIt)
			expect("corrected, not picked up yet", reconcile(), 3, condFalse, reasonRevisionProgressing, condTrue,
				"Waiting for the Deployment controller")
			d.rollOut("corrected", podStarting)
			expect("corrected, starting", reconcile(), 3, condFalse, reasonRevisionProgressing, condTrue,
				"0/1 replicas run Deployment revision 3", "starting: corrected", "still serving: old")
			d.setPod("corrected", podServing)
			d.scaleDown("old", "rejected")
			expect("corrected", reconcile(), 3, condTrue, reasonRevisionApplied, condTrue, "All 1 replicas run Deployment revision 3")
		})
	}
}

// A generation stopped by a missing credential Secret is not applied, and a
// RevisionApplied left by an earlier generation must not describe it.
func TestConfigAppliedMissingCredentials(t *testing.T) {
	life := testValidLife
	s := &keav1alpha1.KeaDhcp4Server{
		ObjectMeta: metav1.ObjectMeta{Name: "nocreds", Namespace: testNamespaceDefault, UID: "uid-nocreds", Generation: 4},
		Spec: keav1alpha1.KeaDhcp4ServerSpec{
			InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{testIfaceEth0}},
			ValidLifetime:    &life,
			LeaseDatabase: &keav1alpha1.DatabaseConfig{Type: "mysql", Name: "kea",
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: "missing"}},
		},
	}
	s.Status.Conditions = []keav1alpha1.ConditionStatus{{Type: keav1alpha1.ConditionTypeConfigApplied, Status: condTrue,
		Reason: reasonRevisionApplied, ObservedGeneration: 3}}
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
		WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}).WithObjects(s).Build()
	if err := reconcileWith(&KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}, s.Name); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(s), s); err != nil {
		t.Fatal(err)
	}
	a := findCondition(s.Status.Conditions, keav1alpha1.ConditionTypeConfigApplied)
	if a == nil || a.Status != condFalse || a.Reason != reasonCredentialsUnavailable || a.ObservedGeneration != 4 {
		t.Errorf("ConfigurationApplied = %+v, want False/%s for generation 4", a, reasonCredentialsUnavailable)
	}
}

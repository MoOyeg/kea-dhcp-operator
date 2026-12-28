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
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// heldServer is a standalone DHCPv4 server with memfile leases, reconciled
// against a fake Deployment controller, with its first pod ("old") serving
// generation 1.
type heldServer struct {
	t *testing.T
	r *KeaDhcp4ServerReconciler
	c client.Client
	d *fakeDeploymentController
}

func newHeldServer(t *testing.T, server *keav1alpha1.KeaDhcp4Server, objs ...client.Object) *heldServer {
	t.Helper()
	server.UID = "uid-held"
	server.Generation = 1
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
		WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}, &appsv1.Deployment{}).
		WithObjects(append(objs, server)...).WithInterceptorFuncs(generations()).Build()
	ex := &fakeExec{results: map[string]execResult{}}
	h := &heldServer{t: t, c: c,
		r: &KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100), Exec: ex},
		d: &fakeDeploymentController{t: t, c: c, crName: testDhcp4CR, component: testComponent4, exec: ex, readyPods: map[string]bool{}}}
	h.reconcile()
	h.d.rollOut("old", podServing)
	h.expect("generation 1 serving", 1, condTrue, reasonRevisionApplied)
	return h
}

func (h *heldServer) reconcile() {
	h.t.Helper()
	if err := reconcileDhcp4(h.r); err != nil {
		h.t.Fatal(err)
	}
}

// expect reconciles and checks ConfigurationApplied, and that Ready still
// follows the serving pod.
func (h *heldServer) expect(step string, gen int64, status, reason string, inMsg ...string) *keav1alpha1.KeaDhcp4Server {
	h.t.Helper()
	h.reconcile()
	s := getDhcp4(h.t, h.c)
	a := conditionOf(s, keav1alpha1.ConditionTypeConfigApplied)
	if a == nil || a.Status != status || a.Reason != reason || a.ObservedGeneration != gen {
		h.t.Fatalf("%s: ConfigurationApplied = %+v, want %s/%s for generation %d", step, a, status, reason, gen)
	}
	for _, m := range inMsg {
		if !strings.Contains(a.Message, m) {
			h.t.Errorf("%s: ConfigurationApplied message %q does not contain %q", step, a.Message, m)
		}
	}
	if r := conditionOf(s, keav1alpha1.ConditionTypeReady); r == nil || r.Status != condTrue {
		h.t.Errorf("%s: Ready = %+v, want True: a pod serves throughout", step, r)
	}
	return s
}

// earlierRelease rewrites the Deployment the way v0.0.35 left it, keeping
// what the Deployment controller wrote.
func (h *heldServer) earlierRelease() corev1.PodTemplateSpec {
	h.t.Helper()
	rev := h.d.get().Annotations[deploymentRevisionAnnotation]
	legacy := simulateEarlierRelease(h.t, h.c, false)
	dep := h.d.get()
	dep.Annotations = map[string]string{deploymentRevisionAnnotation: rev}
	if err := h.c.Update(context.Background(), dep); err != nil {
		h.t.Fatal(err)
	}
	h.d.syncStatus()
	return legacy
}

// A rotated credential that is held back to keep memfile leases is a user
// change the pods do not run with: ConfigurationApplied is False until the
// replacement pod serves with the new credential, and Ready stays True.
func TestConfigAppliedHeldCredentialRotation(t *testing.T) {
	h := newHeldServer(t, memfileWithHostsDB(standaloneDhcp4Server()), credSecret(testCredSecret, "uid-1", testCredPassword))
	_, _, before := workloadState(t, h.c, false)

	rotateSecret(t, h.c, "rotated")
	s := h.expect("rotation held", 1, condFalse, reasonCredentialsRolloutPending,
		"still run with the previous credentials", "The pods keep serving", resources.ApproveCredentialRolloutAnnotation+"=")
	if _, _, held := workloadState(t, h.c, false); !reflect.DeepEqual(before, held) {
		t.Fatal("the rotation changed the pod template of a memfile workload")
	}
	if p := conditionOf(s, keav1alpha1.ConditionTypeCredentialsRolloutPending); p == nil || p.Status != condTrue {
		t.Fatalf("CredentialsRolloutPending = %+v, want True", p)
	}
	h.expect("rotation still held", 1, condFalse, reasonCredentialsRolloutPending)

	// The user approves the restart. The old pod keeps serving with the old
	// credential until the replacement is ready.
	msg := conditionOf(s, keav1alpha1.ConditionTypeConfigApplied).Message
	key := resources.ApproveCredentialRolloutAnnotation + "="
	pending := strings.Fields(msg[strings.Index(msg, key)+len(key):])[0]
	updateDhcp4Spec(t, h.c, func(s *keav1alpha1.KeaDhcp4Server) {
		s.Annotations = map[string]string{resources.ApproveCredentialRolloutAnnotation: pending}
	})
	s = h.expect("approved, not picked up yet", 1, condFalse, reasonRevisionProgressing, "Waiting for the Deployment controller")
	if p := conditionOf(s, keav1alpha1.ConditionTypeCredentialsRolloutPending); p == nil || p.Status != condFalse {
		t.Errorf("CredentialsRolloutPending = %+v after approval, want False", p)
	}
	h.d.rollOut("rotated", podStarting)
	h.expect("replacement starting", 1, condFalse, reasonRevisionProgressing, "starting: rotated", "still serving: old")
	h.d.setPod("rotated", podServing)
	h.d.scaleDown("old")
	h.expect("replacement serving", 1, condTrue, reasonRevisionApplied, "All 1 replicas run Deployment revision 2")
}

// A workload from a release that recorded no applied generation keeps its
// template on upgrade. When the CR status shows that release reconciled the
// current generation, only the operator's template is held and the
// configuration counts as applied. When it does not, the held template may
// lack a user's change: the hold stays and ConfigurationApplied is Unknown
// until the template is applied.
func TestConfigAppliedUnverifiedHeldTemplate(t *testing.T) {
	h := newHeldServer(t, standaloneDhcp4Server())

	// Upgrade with nothing else changed.
	legacy := h.earlierRelease()
	s := h.expect("template-only hold", 1, condTrue, reasonRevisionApplied)
	if p := conditionOf(s, keav1alpha1.ConditionTypeRestartPending); p == nil || p.Status != condTrue {
		t.Fatalf("RestartPending = %+v, want True", p)
	}
	tmpl, anns := currentTemplate(t, h.c, false)
	if !reflect.DeepEqual(tmpl, legacy) || anns[resources.UnverifiedGenerationAnnotation] != "" {
		t.Fatalf("template-only hold: template changed or marked unverified (%v)", anns)
	}

	// Upgrade together with a spec change that the earlier release never
	// reconciled and that leaves the Kea configuration alone.
	legacy = h.earlierRelease()
	updateDhcp4Spec(t, h.c, func(s *keav1alpha1.KeaDhcp4Server) {
		s.Spec.Container.ImagePullPolicy = corev1.PullAlways
		s.Generation++
	})
	for _, step := range []string{"ambiguous hold", "ambiguous hold, again"} {
		s = h.expect(step, 2, condUnknown, reasonGenerationUnverified,
			"did not record reconciling generation 2", resources.ApproveRestartAnnotation+"="+resources.TemplateRevision)
		if p := conditionOf(s, keav1alpha1.ConditionTypeRestartPending); p == nil || p.Status != condTrue {
			t.Fatalf("%s: RestartPending = %+v, want True", step, p)
		}
		tmpl, anns = currentTemplate(t, h.c, false)
		if !reflect.DeepEqual(tmpl, legacy) {
			t.Fatalf("%s: the pod template changed, which restarts pods that keep memfile leases", step)
		}
		if anns[resources.UnverifiedGenerationAnnotation] != "2" {
			t.Fatalf("%s: unverified generation = %q, want 2", step, anns[resources.UnverifiedGenerationAnnotation])
		}
	}

	// The next spec change applies the current template, and the mark goes.
	updateDhcp4Spec(t, h.c, func(s *keav1alpha1.KeaDhcp4Server) {
		s.Spec.Container.ImagePullPolicy = corev1.PullIfNotPresent
		s.Generation++
	})
	h.expect("spec change, not picked up yet", 3, condFalse, reasonRevisionProgressing, "Waiting for the Deployment controller")
	tmpl, anns = currentTemplate(t, h.c, false)
	if hasLegacyMarker(tmpl) || anns[resources.UnverifiedGenerationAnnotation] != "" {
		t.Fatalf("spec change: template still held or still marked unverified (%v)", anns)
	}
	h.d.rollOut("new", podServing)
	h.d.scaleDown("old")
	h.expect("spec change applied", 3, condTrue, reasonRevisionApplied)
}

func TestDecideTemplateHoldUnverified(t *testing.T) {
	owner := &keav1alpha1.KeaDhcp4Server{ObjectMeta: metav1.ObjectMeta{Generation: 3}}
	workload := func(anns map[string]string) *appsv1.Deployment {
		return workloadWith(map[string]string{resources.ConfigHashAnnotation: hashCfg}, anns)
	}
	gen, unverified := resources.AppliedGenerationAnnotation, resources.UnverifiedGenerationAnnotation
	tests := []struct {
		name       string
		anns       map[string]string
		observed   int64
		configHash string
		wantHeld   bool
		want       string
		wantClear  bool
	}{
		{"no record, status shows this generation reconciled", nil, 3, hashCfg, true, "", false},
		{"no record, status shows an earlier generation", nil, 2, hashCfg, true, "3", false},
		{"no record, never reconciled", nil, 0, hashCfg, true, "3", false},
		{"recorded generation needs no status", map[string]string{gen: "3"}, 0, hashCfg, true, "", false},
		{"mark persists once the generation is recorded", map[string]string{gen: "3", unverified: "3"}, 3, hashCfg, true, "3", false},
		{"a spec change applies and clears the mark", map[string]string{gen: "2", unverified: "2"}, 2, hashCfg, false, "", true},
		{"a configuration change applies and clears the mark", map[string]string{gen: "3", unverified: "3"}, 3, hashCfg2, false, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := decideTemplateHold(workload(tc.anns), owner, tc.observed, false, configHashes{current: tc.configHash}, "")
			if held := h.keep != nil; held != tc.wantHeld || h.unverified != tc.want || h.clearUnverified != tc.wantClear {
				t.Errorf("held=%v unverified=%q clear=%v, want %v %q %v", held, h.unverified, h.clearUnverified, tc.wantHeld, tc.want, tc.wantClear)
			}
		})
	}
}

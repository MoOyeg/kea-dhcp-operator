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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// mounted returns the ConfigMaps and Secrets a pod mounts.
func (w *rolloutWorld) mounted(pod *corev1.Pod) []client.Object {
	var out []client.Object
	for _, v := range pod.Spec.Volumes {
		switch {
		case v.ConfigMap != nil:
			out = append(out, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: v.ConfigMap.Name, Namespace: pod.Namespace}})
		case v.Secret != nil:
			out = append(out, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: v.Secret.SecretName, Namespace: pod.Namespace}})
		}
	}
	return out
}

// wantMounts fails when an object the pod mounts does not exist.
func (w *rolloutWorld) wantMounts(pod *corev1.Pod, when string) {
	w.t.Helper()
	objects := w.mounted(pod)
	if len(objects) == 0 {
		w.t.Fatalf("pod %s mounts no ConfigMap or Secret", pod.Name)
	}
	for _, obj := range objects {
		err := w.c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
		if apierrors.IsNotFound(err) {
			w.t.Errorf("%s: %T %s, which pod %s of the StatefulSet's current revision mounts, is gone: the pod cannot start again",
				when, obj, obj.GetName(), pod.Name)
		} else if err != nil {
			w.t.Fatal(err)
		}
	}
}

// A rollout stops after its first pod, and the pod template changes again
// before it is done. The StatefulSet controller still creates every pod
// below the partition from the revision the rollout started from, so the
// configuration that revision mounts is still in use: by the pod that has
// not been replaced, and by that pod when it is deleted and created again,
// which is what the operator's own messages ask the user to do. The cleanup
// of configuration revisions must not remove it, whether or not the pod
// exists at that moment.
func TestHARolloutSecondChangeKeepsTheConfigurationOfTheOlderPod(t *testing.T) {
	for name, start := range map[string]func(t *testing.T) (*rolloutWorld, func()){
		"pods of the current release": func(t *testing.T) (*rolloutWorld, func()) {
			w := newRolloutWorld(t, haDhcp4Server(2))
			return w, func() { w.change(newLifetime(7200)) }
		},
		"pods of an earlier release": func(t *testing.T) (*rolloutWorld, func()) {
			w := newLegacyWorld(t)
			return w, w.approveRestart
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, firstChange := start(t)
			ctx := context.Background()
			pod0, pod1 := w.uid(0), w.uid(1)
			older := w.pods()[0].DeepCopy()
			began := w.sts().Status.CurrentRevision

			// The first change replaces pod 1, and the replacement cannot
			// join: the rollout stays where it is.
			firstChange()
			w.steps(2)
			w.link = false
			w.syncStatefulSet()
			w.steps(2)
			if w.partition() != 1 || w.uid(0) != pod0 || w.uid(1) == pod1 {
				t.Fatalf("after the first step: partition %d, pod 0 replaced %t, pod 1 replaced %t: %s",
					w.partition(), w.uid(0) != pod0, w.uid(1) != pod1, w.condition().Message)
			}

			// The template changes again. Pod 0 keeps running what it ran.
			w.change(newLifetime(10800))
			w.steps(4)
			sts := w.sts()
			if w.uid(0) != pod0 || sts.Status.CurrentRevision != began || sts.Status.UpdateRevision == began {
				t.Fatalf("after the second change: pod 0 replaced %t, current revision %s (began at %s), update revision %s",
					w.uid(0) != pod0, sts.Status.CurrentRevision, began, sts.Status.UpdateRevision)
			}
			w.wantMounts(older, "with the older pod running")

			// kubectl delete pod: the operator reconciles while the pod is
			// gone, before the StatefulSet controller creates it again.
			if err := w.c.Delete(ctx, w.pods()[0]); err != nil {
				t.Fatal(err)
			}
			delete(w.kea, w.podName(0))
			for i := 0; i < 3; i++ {
				w.reconcile()
			}
			w.wantMounts(older, "with the older pod deleted")
			if t.Failed() {
				return
			}

			// The StatefulSet controller creates it again from the revision
			// the rollout began with.
			w.syncStatefulSet()
			again := w.pods()[0]
			if again == nil || again.UID == pod0 || again.Labels[appsv1.ControllerRevisionHashLabelKey] != began {
				t.Fatalf("pod 0 created again: %+v", again)
			}
			w.wantMounts(again, "with the older pod created again")
			for i := 0; i < 3; i++ {
				w.step()
			}
			w.wantMounts(w.pods()[0], "after further reconciles")
			if got := w.pods()[0].Labels[appsv1.ControllerRevisionHashLabelKey]; got != began && w.partition() > 0 {
				t.Errorf("pod 0 runs revision %s behind partition %d, want %s", got, w.partition(), began)
			}
		})
	}
}

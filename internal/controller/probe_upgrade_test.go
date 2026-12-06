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
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// rev5Objects reads the objects v0.0.39 (template revision 5) wrote for a
// workload golden fixture; testdata/workload-golden-rev5 is a frozen copy.
func rev5Objects(t *testing.T, name string) []client.Object {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "workload-golden-rev5", name+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var objs []client.Object
	for _, doc := range strings.Split(string(data), "---\n") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		kind, body, _ := strings.Cut(doc, "\n")
		var obj client.Object
		switch strings.TrimPrefix(kind, "# ") {
		case kindStatefulSet:
			obj = &appsv1.StatefulSet{}
		case kindDeployment:
			obj = &appsv1.Deployment{}
		case "Service":
			obj = &corev1.Service{}
		case "ConfigMap":
			obj = &corev1.ConfigMap{}
		case "Secret":
			obj = &corev1.Secret{}
		default:
			t.Fatalf("%s: unknown kind %q", name, kind)
		}
		if err := yaml.Unmarshal([]byte(body), obj); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		objs = append(objs, obj)
	}
	return objs
}

// Template revision 6 adds the probe control socket to every rendered
// configuration and probes to every pod template. Upgrading must still leave
// pods that keep memfile leases in pod-local storage alone, as for any other
// template revision: the configuration change it makes is not a reason to
// restart them. All golden fixtures are such workloads.
func TestRevision6UpgradeHoldsMemfilePods(t *testing.T) {
	for name, cr := range legacyWorkloadFixtures() {
		t.Run(name, func(t *testing.T) {
			existing := rev5Objects(t, name)
			var before *corev1.PodTemplateSpec
			for _, o := range existing {
				if tmpl := podTemplate(o); tmpl != nil {
					before = tmpl.DeepCopy()
				}
			}
			if before == nil {
				t.Fatal("no workload in the golden objects")
			}

			cr = cr.DeepCopyObject().(client.Object)
			c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
				WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}, &keav1alpha1.KeaDhcp6Server{}).
				WithObjects(append(existing, cr)...).Build()
			var r interface {
				Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
			}
			var conds func() []keav1alpha1.ConditionStatus
			switch o := cr.(type) {
			case *keav1alpha1.KeaDhcp4Server:
				r = &KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}
				conds = func() []keav1alpha1.ConditionStatus { return o.Status.Conditions }
			case *keav1alpha1.KeaDhcp6Server:
				r = &KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}
				conds = func() []keav1alpha1.ConditionStatus { return o.Status.Conditions }
			}
			workload := func() *corev1.PodTemplateSpec {
				t.Helper()
				if err := reconcileWith(r, cr.GetName()); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(cr), cr); err != nil {
					t.Fatal(err)
				}
				for _, o := range existing {
					if podTemplate(o) == nil {
						continue
					}
					got := o.DeepCopyObject().(client.Object)
					if err := c.Get(context.Background(), client.ObjectKeyFromObject(o), got); err != nil {
						t.Fatal(err)
					}
					return podTemplate(got)
				}
				return nil
			}

			after := workload()
			if !equality.Semantic.DeepEqual(before, after) {
				t.Fatalf("the upgrade changed the pod template of a memfile workload, which restarts its pods and discards its leases")
			}
			if cond := findCondition(conds(), keav1alpha1.ConditionTypeRestartPending); cond == nil || cond.Status != condTrue {
				t.Errorf("RestartPending = %+v, want True", cond)
			}

			// Approving revision 6 applies it, probes included.
			cr.SetAnnotations(map[string]string{resources.ApproveRestartAnnotation: resources.TemplateRevision})
			if err := c.Update(context.Background(), cr); err != nil {
				t.Fatal(err)
			}
			after = workload()
			if equality.Semantic.DeepEqual(before, after) {
				t.Fatal("the approved restart did not apply the new pod template")
			}
			if after.Spec.Containers[0].ReadinessProbe == nil {
				t.Error("the approved template has no readiness probe")
			}
		})
	}
}

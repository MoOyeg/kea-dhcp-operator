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
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
)

// The golden files change only together with resources.TemplateRevision: a
// change to these objects restarts pods on upgrade. They were last
// regenerated for revision 5 (stale PID file removal, #22).
var updateWorkloadGolden = flag.Bool("update-workload-golden", false,
	"rewrite testdata/workload-golden from the current code")

// Servers whose spec predates high-availability.http-listener-port. The
// golden files hold every object the operator writes for them (pod
// templates, Services, ConfigMaps, Secrets) as rendered by the code before
// that field was added. The operator must keep writing exactly these
// objects, so an upgrade restarts no pod and moves no port.
func legacyWorkloadFixtures() map[string]client.Object {
	port8000, port8080, port8001 := int32(8000), int32(8080), int32(8001)
	haWith := func(cs *keav1alpha1.ControlSocket) *keav1alpha1.KeaDhcp4Server {
		s := haDhcp4Server(2)
		s.Spec.ControlSocket = cs
		return s
	}
	standalone := haDhcp4Server(1)
	standalone.Spec.HighAvailability = nil
	standalone.Spec.ControlSocket = &keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: testListenAny4, SocketPort: &port8001}

	life := testValidLife
	dhcp6 := &keav1alpha1.KeaDhcp6Server{
		ObjectMeta: metav1.ObjectMeta{Name: testDhcp4CR, Namespace: testNamespaceDefault, UID: "uid-golden-6"},
		Spec: keav1alpha1.KeaDhcp6ServerSpec{
			InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{testIfaceEth0}},
			ValidLifetime:    &life,
			ControlSocket:    &keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketPort: &port8000},
			HighAvailability: &keav1alpha1.HAConfig{Mode: testHAModeLB, Peers: []keav1alpha1.HAPeer{
				{Name: testPeerPrimary, Role: testRolePrimary}, {Name: testPeerSecond, Role: testRoleSecond}}},
		},
	}
	return map[string]client.Object{
		// The e2e Simple HA layout: HTTP control socket on loopback, port shared.
		"dhcp4-ha-http-loopback-8000": haWith(&keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketPort: &port8000}),
		"dhcp4-ha-unix":               haWith(&keav1alpha1.ControlSocket{SocketType: socketTypeUnix, SocketName: "/var/run/kea/kea-dhcp4-ctrl.sock"}),
		"dhcp4-ha-unix-port-8080": haWith(&keav1alpha1.ControlSocket{SocketType: socketTypeUnix,
			SocketName: "/var/run/kea/kea-dhcp4-ctrl.sock", SocketPort: &port8080}),
		"dhcp4-ha-no-control-socket": haWith(nil),
		"dhcp4-standalone-http":      standalone,
		"dhcp6-ha-http-8000":         dhcp6,
	}
}

// dumpWorkload reconciles obj with a fake client and returns every object
// the operator wrote, without server-assigned metadata, as YAML.
func dumpWorkload(t *testing.T, obj client.Object) []byte {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
		WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}, &keav1alpha1.KeaDhcp6Server{}).WithObjects(obj).Build()
	var r interface {
		Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
	}
	switch obj.(type) {
	case *keav1alpha1.KeaDhcp4Server:
		r = &KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}
	case *keav1alpha1.KeaDhcp6Server:
		r = &KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}
	}
	// Twice: the second pass must be a no-op for the golden to be stable.
	for range 2 {
		if err := reconcileWith(r, obj.GetName()); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}

	ctx := context.Background()
	var docs []string
	add := func(kind string, items []client.Object) {
		sort.Slice(items, func(i, j int) bool { return items[i].GetName() < items[j].GetName() })
		for _, o := range items {
			o.SetResourceVersion("")
			o.SetManagedFields(nil)
			o.SetCreationTimestamp(metav1.Time{})
			o.SetGeneration(0)
			out, err := yaml.Marshal(o)
			if err != nil {
				t.Fatal(err)
			}
			docs = append(docs, "# "+kind+"\n"+string(out))
		}
	}
	var sts appsv1.StatefulSetList
	var deps appsv1.DeploymentList
	var svcs corev1.ServiceList
	var cms corev1.ConfigMapList
	var secrets corev1.SecretList
	for _, l := range []client.ObjectList{&sts, &deps, &svcs, &cms, &secrets} {
		if err := c.List(ctx, l, client.InNamespace(testNamespaceDefault)); err != nil {
			t.Fatal(err)
		}
	}
	objs := func(n int, at func(int) client.Object) []client.Object {
		out := make([]client.Object, n)
		for i := range out {
			out[i] = at(i)
		}
		return out
	}
	for i := range sts.Items {
		sts.Items[i].Status = appsv1.StatefulSetStatus{}
	}
	for i := range deps.Items {
		deps.Items[i].Status = appsv1.DeploymentStatus{}
	}
	add(kindStatefulSet, objs(len(sts.Items), func(i int) client.Object { return &sts.Items[i] }))
	add(kindDeployment, objs(len(deps.Items), func(i int) client.Object { return &deps.Items[i] }))
	add("Service", objs(len(svcs.Items), func(i int) client.Object { return &svcs.Items[i] }))
	add("ConfigMap", objs(len(cms.Items), func(i int) client.Object { return &cms.Items[i] }))
	add("Secret", objs(len(secrets.Items), func(i int) client.Object { return &secrets.Items[i] }))
	var b bytes.Buffer
	for _, d := range docs {
		b.WriteString("---\n" + d)
	}
	return b.Bytes()
}

func TestLegacyWorkloadsRenderUnchanged(t *testing.T) {
	dir := filepath.Join("testdata", "workload-golden")
	for name, obj := range legacyWorkloadFixtures() {
		t.Run(name, func(t *testing.T) {
			got := dumpWorkload(t, obj)
			path := filepath.Join(dir, name+".yaml")
			if *updateWorkloadGolden {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading %s: %v", path, err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("objects for %s differ from %s, written before http-listener-port existed; "+
					"an upgrade would restart pods or move ports.\n--- got ---\n%s", name, path, got)
			}
		})
	}
}

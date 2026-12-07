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
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// wasReady is the status an object had while its earlier configuration ran.
func wasReady() []keav1alpha1.ConditionStatus {
	return []keav1alpha1.ConditionStatus{
		{Type: keav1alpha1.ConditionTypeReady, Status: condTrue, Reason: reasonDeploymentReady},
		{Type: keav1alpha1.ConditionTypeConfigValid, Status: condTrue, Reason: "ConfigRendered"},
	}
}

func TestMarkConfigInvalid(t *testing.T) {
	conds := wasReady()
	markConfigInvalid(&conds, "SomeReason", "some message")
	cv, ready := findCondition(conds, keav1alpha1.ConditionTypeConfigValid), findCondition(conds, keav1alpha1.ConditionTypeReady)
	if cv.Status != condFalse || cv.Reason != "SomeReason" || cv.Message != "some message" {
		t.Errorf("ConfigurationValid = %+v", cv)
	}
	if ready.Status != condFalse || ready.Reason != reasonConfigurationInvalid || !strings.Contains(ready.Message, "SomeReason") {
		t.Errorf("Ready = %+v, want False/%s naming SomeReason", ready, reasonConfigurationInvalid)
	}
}

// Every early stop on an invalid spec must clear Ready, so every write of
// ConfigurationValid other than "True" must go through markConfigInvalid.
// This also covers the paths no spec can reach in a test (the DHCP-DDNS and
// Control Agent renderers only fail on a JSON encoding error).
func TestConfigInvalidAlwaysClearsReady(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == testFnMarkConfigInvalid {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) < 3 {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "setCondition" {
					return true
				}
				if sel, ok := call.Args[1].(*ast.SelectorExpr); !ok || sel.Sel.Name != "ConditionTypeConfigValid" {
					return true
				}
				checked++
				if lit, ok := call.Args[2].(*ast.BasicLit); ok && lit.Value == `"True"` {
					return true
				}
				t.Errorf("%s: %s sets ConfigurationValid to something other than True without markConfigInvalid",
					fset.Position(call.Pos()), fn.Name.Name)
				return true
			})
		}
	}
	if checked == 0 {
		t.Fatal("found no ConfigurationValid writes; the check is not looking at the controllers")
	}
}

// readyOf returns the Ready condition of obj after fetching it.
func readyOf(t *testing.T, c client.Client, obj client.Object, conds func() []keav1alpha1.ConditionStatus) *keav1alpha1.ConditionStatus {
	t.Helper()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	return findCondition(conds(), keav1alpha1.ConditionTypeReady)
}

// markWorkloadReady sets every replica of the named Deployment or StatefulSet
// ready, as the kubelet would.
func markWorkloadReady(t *testing.T, c client.Client, name string, sts bool) {
	t.Helper()
	ctx := context.Background()
	key := types.NamespacedName{Name: name, Namespace: testNamespaceDefault}
	if sts {
		s := &appsv1.StatefulSet{}
		if err := c.Get(ctx, key, s); err != nil {
			t.Fatalf("StatefulSet %s: %v", name, err)
		}
		s.Status.Replicas, s.Status.ReadyReplicas = *s.Spec.Replicas, *s.Spec.Replicas
		if err := c.Status().Update(ctx, s); err != nil {
			t.Fatal(err)
		}
		return
	}
	d := &appsv1.Deployment{}
	if err := c.Get(ctx, key, d); err != nil {
		t.Fatalf("Deployment %s: %v", name, err)
	}
	d.Status.Replicas, d.Status.ReadyReplicas = *d.Spec.Replicas, *d.Spec.Replicas
	if err := c.Status().Update(ctx, d); err != nil {
		t.Fatal(err)
	}
}

// Each early stop a spec can reach: a resource that was Ready reports
// Ready=False/ConfigurationInvalid, and once the spec is fixed, Ready follows
// the workload again (False while replicas start, True once they are ready).
func TestInvalidSpecClearsReadyAndRecovers(t *testing.T) {
	ctx := context.Background()
	ttl := int32(600)
	port := int32(8001)

	type tc struct {
		name     string
		obj      client.Object
		conds    func() []keav1alpha1.ConditionStatus
		breakIt  func()
		fixIt    func()
		reconcil func(c client.Client) error
		workload string
		sts      bool
		reason   string
	}
	var cases []tc

	// DHCPv4, standalone: the renderer refuses ddns-ttl with ddns-ttl-percent.
	{
		s := haDhcp4Server(1)
		s.Spec.HighAvailability = nil
		s.Status.Conditions = wasReady()
		cases = append(cases, tc{
			name: "KeaDhcp4Server render error", obj: s, conds: func() []keav1alpha1.ConditionStatus { return s.Status.Conditions },
			breakIt: func() { s.Spec.DDNSTTL, s.Spec.DDNSTTLPercent = &ttl, ttlPercentJSON("0.5") },
			fixIt:   func() { s.Spec.DDNSTTLPercent = nil },
			reconcil: func(c client.Client) error {
				return reconcileWith(&KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}, s.Name)
			},
			workload: resources.DeploymentName(s.Name, resources.ComponentDhcp4), reason: reasonRenderError,
		})
	}
	// DHCPv4, HA: an invalid HA plan (duplicate peer names).
	{
		s := haDhcp4Server(2)
		s.Status.Conditions = wasReady()
		cases = append(cases, tc{
			name: "KeaDhcp4Server invalid HA plan", obj: s, conds: func() []keav1alpha1.ConditionStatus { return s.Status.Conditions },
			breakIt: func() { s.Spec.HighAvailability.Peers[1].Name = s.Spec.HighAvailability.Peers[0].Name },
			fixIt:   func() { s.Spec.HighAvailability.Peers[1].Name = testPeerSecond },
			reconcil: func(c client.Client) error {
				return reconcileWith(&KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}, s.Name)
			},
			workload: resources.StatefulSetName(s.Name, resources.ComponentDhcp4), sts: true, reason: reasonRenderError,
		})
	}
	// DHCPv4, HA: an HTTP control socket colliding with the HA listener.
	{
		s := haDhcp4Server(2)
		s.Status.Conditions = wasReady()
		cases = append(cases, tc{
			name: "KeaDhcp4Server HA listener collision", obj: s, conds: func() []keav1alpha1.ConditionStatus { return s.Status.Conditions },
			breakIt: func() {
				s.Spec.ControlSocket = &keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: testListenAny4, SocketPort: &port}
			},
			fixIt: func() { haPort := int32(8100); s.Spec.HighAvailability.HTTPListenerPort = &haPort },
			reconcil: func(c client.Client) error {
				return reconcileWith(&KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}, s.Name)
			},
			workload: resources.StatefulSetName(s.Name, resources.ComponentDhcp4), sts: true, reason: reasonRenderError,
		})
	}
	// DHCPv6: the same DDNS conflict.
	{
		life := testValidLife
		s := &keav1alpha1.KeaDhcp6Server{
			ObjectMeta: metav1.ObjectMeta{Name: "ready6", Namespace: testNamespaceDefault, UID: "uid-ready6"},
			Spec: keav1alpha1.KeaDhcp6ServerSpec{
				InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{testIfaceEth0}},
				ValidLifetime:    &life,
			},
		}
		s.Status.Conditions = wasReady()
		cases = append(cases, tc{
			name: "KeaDhcp6Server render error", obj: s, conds: func() []keav1alpha1.ConditionStatus { return s.Status.Conditions },
			breakIt: func() { s.Spec.DDNSTTL, s.Spec.DDNSTTLPercent = &ttl, ttlPercentJSON("0.25") },
			fixIt:   func() { s.Spec.DDNSTTLPercent = nil },
			reconcil: func(c client.Client) error {
				return reconcileWith(&KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}, s.Name)
			},
			workload: resources.DeploymentName(s.Name, resources.ComponentDhcp6), reason: reasonRenderError,
		})
	}
	// Control Agent: no image, then a non-UNIX socket.
	for _, reason := range []string{reasonImageRequired, reasonUnsupportedSocket} {
		a := &keav1alpha1.KeaControlAgent{ObjectMeta: metav1.ObjectMeta{Name: "ready-ca-" + strings.ToLower(reason[:5]), Namespace: testNamespaceDefault}}
		a.Spec.Container.Image = testCtrlAgentImage
		a.Status.Conditions = wasReady()
		breakIt := func() { a.Spec.Container.Image = "" }
		fixIt := func() { a.Spec.Container.Image = testCtrlAgentImage }
		if reason == reasonUnsupportedSocket {
			breakIt = func() {
				a.Spec.ControlSockets = &keav1alpha1.AgentControlSockets{D2: &keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketPort: &port}}
			}
			fixIt = func() {
				a.Spec.ControlSockets = &keav1alpha1.AgentControlSockets{D2: &keav1alpha1.ControlSocket{SocketType: socketTypeUnix, SocketName: "/var/run/kea/d2.sock"}}
			}
		}
		cases = append(cases, tc{
			name: "KeaControlAgent " + reason, obj: a, conds: func() []keav1alpha1.ConditionStatus { return a.Status.Conditions },
			breakIt: breakIt, fixIt: fixIt,
			reconcil: func(c client.Client) error {
				return reconcileWith(&KeaControlAgentReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}, a.Name)
			},
			workload: resources.DeploymentName(a.Name, "ctrl-agent"), reason: reason,
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.breakIt()
			c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
				WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}, &keav1alpha1.KeaDhcp6Server{}, &keav1alpha1.KeaControlAgent{},
					&appsv1.Deployment{}, &appsv1.StatefulSet{}).
				WithObjects(tc.obj).Build()
			_ = tc.reconcil(c) // render errors return an error to requeue

			r := readyOf(t, c, tc.obj, tc.conds)
			if r == nil || r.Status != condFalse || r.Reason != reasonConfigurationInvalid {
				t.Fatalf("invalid spec: Ready = %+v, want False/%s", r, reasonConfigurationInvalid)
			}
			if cv := findCondition(tc.conds(), keav1alpha1.ConditionTypeConfigValid); cv == nil || cv.Status != condFalse || cv.Reason != tc.reason {
				t.Fatalf("invalid spec: ConfigurationValid = %+v, want False/%s", cv, tc.reason)
			}
			// The DHCP servers also say the generation was not applied.
			if strings.HasPrefix(tc.name, "KeaDhcp") {
				a := findCondition(tc.conds(), keav1alpha1.ConditionTypeConfigApplied)
				if a == nil || a.Status != condFalse || a.Reason != reasonConfigurationInvalid || a.ObservedGeneration != tc.obj.GetGeneration() {
					t.Fatalf("invalid spec: ConfigurationApplied = %+v, want False/%s for generation %d", a, reasonConfigurationInvalid, tc.obj.GetGeneration())
				}
			} else if findCondition(tc.conds(), keav1alpha1.ConditionTypeConfigApplied) != nil {
				t.Fatal("ConfigurationApplied on a resource that does not report it")
			}

			tc.fixIt()
			if err := c.Update(ctx, tc.obj); err != nil {
				t.Fatal(err)
			}
			if err := tc.reconcil(c); err != nil {
				t.Fatalf("reconcile after the fix: %v", err)
			}
			if r := readyOf(t, c, tc.obj, tc.conds); r == nil || r.Status != condFalse || r.Reason != "DeploymentProgressing" {
				t.Fatalf("fixed, replicas not ready: Ready = %+v, want False/DeploymentProgressing", r)
			}
			markWorkloadReady(t, c, tc.workload, tc.sts)
			if err := tc.reconcil(c); err != nil {
				t.Fatalf("reconcile with ready replicas: %v", err)
			}
			if r := readyOf(t, c, tc.obj, tc.conds); r == nil || r.Status != condTrue || r.Reason != reasonDeploymentReady {
				t.Fatalf("fixed, replicas ready: Ready = %+v, want True/DeploymentReady", r)
			}
		})
	}
}

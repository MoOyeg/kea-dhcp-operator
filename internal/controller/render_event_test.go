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
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
)

const (
	testEventConfigRenderError = "ConfigRenderError"
	testFnMarkConfigInvalid    = "markConfigInvalid"
)

// drainWarnings returns the Warning events recorded since the last call.
func drainWarnings(r *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-r.Events:
			if strings.HasPrefix(e, "Warning") {
				out = append(out, e)
			}
		default:
			return out
		}
	}
}

func TestMarkConfigInvalidReportsChanges(t *testing.T) {
	var conds []keav1alpha1.ConditionStatus
	for i, step := range []struct {
		reason, msg string
		want        bool
	}{
		{reasonRenderError, "a", true},    // first time
		{reasonRenderError, "a", false},   // unchanged
		{reasonRenderError, "b", true},    // new message
		{reasonImageRequired, "b", true},  // new reason
		{reasonImageRequired, "b", false}, // unchanged
	} {
		if got := markConfigInvalid(&conds, step.reason, step.msg); got != step.want {
			t.Errorf("step %d (%s/%s): changed = %v, want %v", i, step.reason, step.msg, got, step.want)
		}
	}
	setCondition(&conds, keav1alpha1.ConditionTypeConfigValid, condTrue, "ConfigRendered", "")
	if !markConfigInvalid(&conds, reasonImageRequired, "b") {
		t.Error("after a valid spec, the same problem again must count as a change")
	}
}

// In every function that calls markConfigInvalid, Warning events must be
// sent only under its result (Normal events such as Reconciled are not
// affected), and the result must not be discarded. This is a structural
// check, not behavioural coverage: it is the only check on the DHCP-DDNS and
// Control Agent render-error paths, which no spec can trigger (their
// renderers only fail on a JSON encoding error).
func TestWarningsFollowConfigInvalidChanges(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	callers := 0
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
			results := markConfigInvalidResults(t, fset, fn)
			if len(results) == 0 {
				continue
			}
			callers++
			guarded := bodiesTesting(fn, results)
			for _, call := range warningEvents(fn) {
				if !within(call, guarded) {
					t.Errorf("%s: %s sends a Warning event that is not guarded by markConfigInvalid's result",
						fset.Position(call.Pos()), fn.Name.Name)
				}
			}
		}
	}
	if callers < 5 {
		t.Fatalf("found %d functions calling markConfigInvalid, want at least 5; the check is not looking at the controllers", callers)
	}
}

func isMarkConfigInvalid(e ast.Expr) bool {
	c, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := c.Fun.(*ast.Ident)
	return ok && id.Name == testFnMarkConfigInvalid
}

// markConfigInvalidResults returns the names fn binds to markConfigInvalid's
// result, and reports a call whose result is discarded.
func markConfigInvalidResults(t *testing.T, fset *token.FileSet, fn *ast.FuncDecl) map[string]bool {
	t.Helper()
	results := map[string]bool{}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.ExprStmt:
			if isMarkConfigInvalid(s.X) {
				t.Errorf("%s: %s discards markConfigInvalid's result", fset.Position(s.Pos()), fn.Name.Name)
			}
		case *ast.AssignStmt:
			if len(s.Rhs) == 1 && isMarkConfigInvalid(s.Rhs[0]) {
				for _, l := range s.Lhs {
					if id, ok := l.(*ast.Ident); ok {
						results[id.Name] = true
					}
				}
			}
		}
		return true
	})
	return results
}

// bodiesTesting returns the bodies of the if statements in fn whose condition
// uses one of names.
func bodiesTesting(fn *ast.FuncDecl, names map[string]bool) []*ast.BlockStmt {
	var bodies []*ast.BlockStmt
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		ast.Inspect(ifs.Cond, func(c ast.Node) bool {
			if id, ok := c.(*ast.Ident); ok && names[id.Name] {
				bodies = append(bodies, ifs.Body)
			}
			return true
		})
		return true
	})
	return bodies
}

// warningEvents returns fn's Event/Eventf calls of type EventTypeWarning.
func warningEvents(fn *ast.FuncDecl) []*ast.CallExpr {
	var calls []*ast.CallExpr
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "Event" && sel.Sel.Name != "Eventf") {
			return true
		}
		if typ, ok := call.Args[1].(*ast.SelectorExpr); ok && typ.Sel.Name == "EventTypeWarning" {
			calls = append(calls, call)
		}
		return true
	})
	return calls
}

func within(n ast.Node, blocks []*ast.BlockStmt) bool {
	for _, b := range blocks {
		if n.Pos() >= b.Pos() && n.End() <= b.End() {
			return true
		}
	}
	return false
}

// A render error that persists across retries is announced once; a different
// problem is announced again; the fixed spec announces nothing; the first
// problem coming back after the recovery is announced again.
func TestRenderErrorWarnedOncePerProblem(t *testing.T) {
	ttl, lo := int32(600), int32(60)
	s4 := haDhcp4Server(1)
	s4.Spec.HighAvailability = nil
	life := testValidLife
	s6 := &keav1alpha1.KeaDhcp6Server{
		ObjectMeta: metav1.ObjectMeta{Name: "warn6", Namespace: testNamespaceDefault, UID: "uid-warn6"},
		Spec: keav1alpha1.KeaDhcp6ServerSpec{
			InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{testIfaceEth0}},
			ValidLifetime:    &life,
		},
	}
	cases := []struct {
		name      string
		obj       client.Object
		set       func(pct *apiextensionsv1.JSON, min *int32) // sets ddns-ttl and the given conflicts
		reconcile func(c client.Client, rec *record.FakeRecorder) error
	}{
		{"KeaDhcp4Server", s4,
			func(pct *apiextensionsv1.JSON, min *int32) {
				s4.Spec.DDNSTTL, s4.Spec.DDNSTTLPercent, s4.Spec.DDNSTTLMin = &ttl, pct, min
			},
			func(c client.Client, rec *record.FakeRecorder) error {
				return reconcileWith(&KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: rec}, s4.Name)
			}},
		{"KeaDhcp6Server", s6,
			func(pct *apiextensionsv1.JSON, min *int32) {
				s6.Spec.DDNSTTL, s6.Spec.DDNSTTLPercent, s6.Spec.DDNSTTLMin = &ttl, pct, min
			},
			func(c client.Client, rec *record.FakeRecorder) error {
				return reconcileWith(&KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: rec}, s6.Name)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.set(ttlPercentJSON("0.5"), nil)
			c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
				WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}, &keav1alpha1.KeaDhcp6Server{}).WithObjects(tc.obj).Build()
			rec := record.NewFakeRecorder(100)
			step := func(desc string, retries, want int) {
				t.Helper()
				for range retries {
					_ = tc.reconcile(c, rec)
				}
				w := drainWarnings(rec)
				n := 0
				for _, e := range w {
					if strings.Contains(e, testEventConfigRenderError) {
						n++
					}
				}
				if n != want {
					t.Fatalf("%s: %d %s warnings over %d reconciles, want %d: %v", desc, n, testEventConfigRenderError, retries, want, w)
				}
			}
			update := func(pct *apiextensionsv1.JSON, min *int32) {
				t.Helper()
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(tc.obj), tc.obj); err != nil {
					t.Fatal(err)
				}
				tc.set(pct, min)
				if err := c.Update(context.Background(), tc.obj); err != nil {
					t.Fatal(err)
				}
			}

			step("ddns-ttl with ddns-ttl-percent", 3, 1)
			update(nil, &lo)
			step("then ddns-ttl with ddns-ttl-min (a different message)", 3, 1)
			update(nil, nil)
			step("fixed", 2, 0)
			// Recovery clears the stored problem, so the same problem again is
			// news and must be announced.
			update(ttlPercentJSON("0.5"), nil)
			step("the first problem again, after recovery", 3, 1)
		})
	}
}

// The condition is what suppresses the repeat, so when it cannot be stored
// the next retry warns again.
func TestRenderErrorWarnsAgainWhenStatusIsNotStored(t *testing.T) {
	ttl := int32(600)
	s := haDhcp4Server(1)
	s.Spec.HighAvailability = nil
	s.Spec.DDNSTTL, s.Spec.DDNSTTLPercent = &ttl, ttlPercentJSON("0.5")
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
		WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}).WithObjects(s).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return errors.New("status write refused")
			},
		}).Build()
	rec := record.NewFakeRecorder(100)
	r := &KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: rec}
	for range 2 {
		_ = reconcileWith(r, s.Name)
	}
	if n := len(drainWarnings(rec)); n != 2 {
		t.Errorf("%d warnings over 2 reconciles with failing status writes, want 2", n)
	}
}

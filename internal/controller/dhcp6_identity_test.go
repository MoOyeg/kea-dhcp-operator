package controller

import (
	"reflect"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
)

const identityMode = "hot-standby"

func TestDhcp6DeploymentIdentity(t *testing.T) {
	server := &api.KeaDhcp6Server{}
	ha := &api.HAConfig{ThisServerName: "a", Mode: identityMode, Peers: []api.HAPeer{
		{Name: "a", Role: "primary", URL: "http://[2001:db8::1]:8000/"},
		{Name: "b", Role: "standby", URL: "http://[2001:db8::2]:8000/"},
	}}
	server.Spec.HighAvailability = ha
	check := func(want string) {
		t.Helper()
		_, _, err := renderDhcp6(kea.NewDhcp6ConfigRenderer(&server.Spec), server)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("expected %q, got %v", want, err)
		}
	}
	check("")
	replicas := int32(2)
	server.Spec.Replicas = &replicas
	check("share this-server-name")
	replicas = 1
	check("")
	replicas = 2
	server.Spec.HighAvailability = nil
	check("")
}

func TestDhcp6IdentityUpgrade(t *testing.T) {
	s := &api.KeaDhcp6Server{}
	s.Name, s.Namespace, s.UID = "identity", testNamespaceDefault, "test-uid"
	one := int32(1)
	s.Spec.Replicas = &one
	s.Spec.HighAvailability = &api.HAConfig{Mode: identityMode, ThisServerName: "first", Peers: []api.HAPeer{
		{Name: "first", Role: "primary", URL: "http://192.0.2.1:8000/"},
		{Name: "second", Role: "standby", URL: "http://192.0.2.2:8000/"},
	}}
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).WithStatusSubresource(s).WithObjects(s).Build()
	r := &KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
	if err := reconcileWith(r, s.Name); err != nil {
		t.Fatal(err)
	}
	snapshot := func() (apps.DeploymentSpec, map[string]string) {
		var deps apps.DeploymentList
		var cms core.ConfigMapList
		if err := c.List(t.Context(), &deps); err != nil || len(deps.Items) != 1 {
			t.Fatalf("expected one Deployment: %v", err)
		}
		if err := c.List(t.Context(), &cms); err != nil || len(cms.Items) != 1 {
			t.Fatalf("expected one ConfigMap: %v", err)
		}
		return deps.Items[0].Spec, cms.Items[0].Data
	}
	dep, cm := snapshot()
	key := types.NamespacedName{Name: s.Name, Namespace: s.Namespace}
	if err := c.Get(t.Context(), key, s); err != nil {
		t.Fatal(err)
	}
	*s.Spec.Replicas = 2
	s.Spec.HighAvailability.ThisServerName = "second"
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if err := reconcileWith(r, s.Name); err == nil {
		t.Fatal("accepted duplicate identity")
	}
	after, data := snapshot()
	if !reflect.DeepEqual(dep, after) || !reflect.DeepEqual(cm, data) {
		t.Fatal("modified running configuration")
	}
	if err := c.Get(t.Context(), key, s); err != nil {
		t.Fatal(err)
	}
	condition := findCondition(s.Status.Conditions, api.ConditionTypeConfigValid)
	if condition == nil || condition.Status != string(core.ConditionFalse) || !strings.Contains(condition.Message, "this-server-name") {
		t.Fatalf("unexpected status: %+v", condition)
	}
}

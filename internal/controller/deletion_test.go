package controller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kea "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
)

func TestSkipDeletingOwners(t *testing.T) {
	s := runtime.NewScheme()
	if err := kea.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	for _, tc := range []struct {
		obj           client.Object
		newReconciler func(client.Client) reconcile.Reconciler
	}{
		{&kea.KeaDhcp4Server{}, func(c client.Client) reconcile.Reconciler { return &KeaDhcp4ServerReconciler{Client: c} }},
		{&kea.KeaDhcp6Server{}, func(c client.Client) reconcile.Reconciler { return &KeaDhcp6ServerReconciler{Client: c} }},
		{&kea.KeaServer{}, func(c client.Client) reconcile.Reconciler { return &KeaServerReconciler{Client: c} }},
		{&kea.KeaStorkServer{}, func(c client.Client) reconcile.Reconciler { return &KeaStorkServerReconciler{Client: c} }},
		{&kea.KeaControlAgent{}, func(c client.Client) reconcile.Reconciler { return &KeaControlAgentReconciler{Client: c} }},
		{&kea.KeaDhcpDdns{}, func(c client.Client) reconcile.Reconciler { return &KeaDhcpDdnsReconciler{Client: c} }},
	} {
		tc.obj.SetName("deleting")
		tc.obj.SetNamespace("test")
		tc.obj.SetFinalizers([]string{metav1.FinalizerDeleteDependents})
		tc.obj.SetDeletionTimestamp(&now)
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(tc.obj).Build()
		result, err := tc.newReconciler(c).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc.obj)})
		if err != nil || result != (ctrl.Result{}) {
			t.Errorf("%T: got %v, %v", tc.obj, result, err)
		}
	}
}

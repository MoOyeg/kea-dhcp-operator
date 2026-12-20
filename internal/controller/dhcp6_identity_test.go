package controller

import (
	"strings"
	"testing"

	api "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
)

func TestDhcp6DeploymentIdentity(t *testing.T) {
	server := &api.KeaDhcp6Server{}
	ha := &api.HAConfig{ThisServerName: "a", Mode: "hot-standby", Peers: []api.HAPeer{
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
	server.Spec.HighAvailability = nil
	check("")
}

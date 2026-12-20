package controller

import (
	"bytes"
	"fmt"
	api "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

func TestPeerPostgres(t *testing.T) {
	s := &api.KeaDhcp6Server{}
	n := int32(2)
	s.Spec.Replicas = &n
	s.Spec.InterfacesConfig.Interfaces = []string{"eth0"}
	s.Spec.Subnet6 = []api.Subnet6{{ID: 1, Subnet: "2001:db8:1::/64", PDPools: []api.PDPool{{Prefix: "2001:db8:200::", PrefixLen: 48, DelegatedLen: 56}}}}
	s.Spec.LeaseStorage = &api.LeaseStorage{Type: api.LeaseStorageClaimTemplate}
	s.Spec.HighAvailability = &api.HAConfig{Mode: "hot-standby", ThisServerName: "s1", Peers: []api.HAPeer{
		{Name: "s1", Role: "primary", URL: "http://10.253.186.11:8000/"},
		{Name: "s2", Role: "standby", URL: "http://10.253.186.12:8000/"},
	}}
	db := &api.DatabaseConfig{Type: api.DatabaseTypePostgreSQL, Name: "lease_{peer}", Host: "10.253.186.10", CredentialsSecretRef: &core.LocalObjectReference{Name: "db-{peer}"}}
	s.Spec.LeaseDatabase = db
	c := fake.NewClientBuilder().Build()
	for i := 1; i <= 2; i++ {
		sec := &core.Secret{}
		sec.Namespace = "default"
		sec.Name = fmt.Sprintf("db-s%d", i)
		sec.Data = map[string][]byte{"username": []byte(fmt.Sprintf("peer%d", i)), "password": []byte(fmt.Sprintf("fixture%d", i))}
		if err := c.Create(t.Context(), sec); err != nil {
			t.Fatal(err)
		}
	}
	r := kea.NewDhcp6ConfigRenderer(&s.Spec)
	values, err := resolveCredentialValues(t.Context(), c, "default", dhcp6CredentialEnv(s, r))
	if err != nil {
		t.Fatal(err)
	}
	plan, storage, err := planDhcp6HA(r, s)
	if err != nil || storage.claim == nil {
		t.Fatalf("missing persistent DUID storage: %v", err)
	}
	for i, raw := range plan.configs {
		cfg, err := kea.SubstituteCredentials(raw, values)
		if err != nil || !bytes.Contains(cfg, []byte(fmt.Sprintf("lease_s%d", i+1))) || !bytes.Contains(cfg, []byte(fmt.Sprintf("fixture%d", i+1))) || bytes.Contains(cfg, []byte(fmt.Sprintf("fixture%d", 2-i))) {
			t.Fatalf("wrong peer configuration: %d", i)
		}
	}
	db.Name = "shared"
	if _, _, err := planDhcp6HA(r, s); err == nil {
		t.Fatal("accepted shared lease database")
	}
}

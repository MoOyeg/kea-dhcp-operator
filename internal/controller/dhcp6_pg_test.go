package controller

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	api "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPeerPostgres(t *testing.T) {
	network := fmt.Sprintf("kea-pg-test-%d", os.Getpid())
	if os.Getenv("KEA_CONFIG_CHECK") == "1" {
		if out, err := exec.Command("podman", "network", "create", "--internal", network).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		t.Cleanup(func() {
			if err := exec.Command("podman", "network", "rm", network).Run(); err != nil {
				t.Error(err)
			}
		})
	}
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
	v4 := &api.KeaDhcp4Server{}
	v4.Spec.Replicas = &n
	v4.Spec.HighAvailability = s.Spec.HighAvailability
	v4.Spec.LeaseDatabase = db
	v4.Spec.InterfacesConfig.Interfaces = []string{"eth0"}
	ha := s.Spec.HighAvailability
	off := false
	ha.SyncLeases = &off
	if _, _, err := planDhcp6HA(r, s); err == nil {
		t.Fatal("disabled synchronization on independent databases")
	}
	ha.SyncLeases = nil
	db.Name = "shared"
	if _, _, err := planDhcp6HA(r, s); err == nil {
		t.Fatal("accepted shared lease database with default replication")
	}
	ha.SendLeaseUpdates = &off
	if _, _, err := planDhcp6HA(r, s); err == nil {
		t.Fatal("accepted partial replication settings")
	}
	for _, mode := range []string{"shared", "shared-per-peer-secret", "independent"} {
		ha.SyncLeases = &off
		db.CredentialsSecretRef.Name = "db-s1"
		if mode != "shared" {
			db.CredentialsSecretRef.Name = "db-{peer}"
		}
		if mode == "independent" {
			db.Name = "lease_{peer}"
			ha.SyncLeases = nil
			ha.SendLeaseUpdates = nil
		}
		for _, family := range []string{"4", "6"} {
			t.Run(mode+"/dhcp"+family, func(t *testing.T) {
				var env []core.EnvVar
				var names []string
				var p *haConfigPlan
				var err error
				if family == "4" {
					r4 := kea.NewDhcp4ConfigRenderer(&v4.Spec)
					env = dhcp4CredentialEnv(v4, r4)
					names = dhcp4SecretNames(v4)
					p, _, _, err = renderDhcp4(r4, v4, n, true)
				} else {
					r6 := kea.NewDhcp6ConfigRenderer(&s.Spec)
					env = dhcp6CredentialEnv(s, r6)
					names = dhcp6SecretNames(s)
					p, _, err = planDhcp6HA(r6, s)
				}
				if err != nil {
					t.Fatal(err)
				}
				expected := "db-s1,db-s2"
				if mode == "shared" {
					expected = "db-s1"
				}
				if strings.Join(names, ",") != expected {
					t.Fatalf("wrong Secret watches %v", names)
				}
				values, err := resolveCredentialValues(t.Context(), c, "default", env)
				if err != nil {
					t.Fatal(err)
				}
				for i, raw := range p.configs {
					cfg, err := kea.SubstituteCredentials(raw, values)
					if err != nil {
						t.Fatal(err)
					}
					compact := strings.ReplaceAll(string(cfg), " ", "")
					secret := i + 1
					if mode == "shared" {
						secret = 1
					}
					name := "shared"
					if mode == "independent" {
						name = fmt.Sprintf("lease_s%d", i+1)
					}
					if !strings.Contains(compact, `"name":"`+name+`"`) || !strings.Contains(compact, fmt.Sprintf("fixture%d", secret)) || strings.Contains(compact, fmt.Sprintf("fixture%d", 3-secret)) {
						t.Fatal("wrong database or credentials")
					}
					for _, flag := range []string{"send-lease-updates", "sync-leases"} {
						if strings.Contains(compact, `"`+flag+`":false`) != (mode != "independent") {
							t.Fatal(flag)
						}
					}
					if os.Getenv("KEA_CONFIG_CHECK") == "1" {
						binary := "kea-dhcp" + family
						cmd := exec.Command("podman", "run", "--rm", "-i", "--network", network, "--cap-add", "NET_RAW", "--entrypoint", "sh", "docker.cloudsmith.io/isc/docker/"+binary+":3.0.2", "-ec", "cat >/tmp/config.json\n"+binary+" -t /tmp/config.json")
						cmd.Stdin = bytes.NewReader(cfg)
						if out, err := cmd.CombinedOutput(); err != nil {
							t.Fatalf("%v: %s", err, out)
						}
					}
				}
			})
		}
	}
}

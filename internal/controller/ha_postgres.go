package controller

import (
	"fmt"
	"strings"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	corev1 "k8s.io/api/core/v1"
)

func leaseCredentialEnv(db *keav1alpha1.DatabaseConfig, ha *keav1alpha1.HAConfig, replicas *int32, creds *kea.DBCredentials) []corev1.EnvVar {
	var secretEnvVars []corev1.EnvVar
	if dbs := peerLeaseDBs(db, ha, replicas); dbs != nil {
		for i, db := range dbs {
			envs, _, _ := dbCredentialEnvVars(fmt.Sprintf("KEA_LEASE_DB_%d", i), db)
			secretEnvVars = append(secretEnvVars, envs...)
		}
	} else if db != nil && db.CredentialsSecretRef != nil {
		envs, userPh, passPh := dbCredentialEnvVars("KEA_LEASE_DB", db)
		secretEnvVars = append(secretEnvVars, envs...)
		*creds = kea.DBCredentials{User: userPh, Password: passPh}
	}
	return secretEnvVars
}

// A fixed name selects shared storage. Never infer that replication is disabled.
func postgresRenderer(base haConfigRenderer, db *keav1alpha1.DatabaseConfig, ha *keav1alpha1.HAConfig, replicas *int32) (haConfigRenderer, error) {
	if db == nil || db.Type != keav1alpha1.DatabaseTypePostgreSQL || replicas == nil || *replicas != 2 || ha == nil || len(ha.Peers) != 2 {
		return base, nil
	}
	if db.CredentialsSecretRef == nil || db.CredentialsSecretRef.Name == "" || strings.TrimSpace(db.Name) == "" {
		return nil, fmt.Errorf("PostgreSQL HA requires a database name and credentialsSecretRef.name")
	}
	updates, sync := ha.SendLeaseUpdates, ha.SyncLeases
	if !strings.Contains(db.Name, "{peer}") {
		if updates == nil || *updates || sync == nil || *sync {
			return nil, fmt.Errorf("shared PostgreSQL requires send-lease-updates: false and sync-leases: false")
		}
		if len(db.Name) > 63 {
			return nil, fmt.Errorf("PostgreSQL name exceeds 63 bytes")
		}
		if !strings.Contains(db.CredentialsSecretRef.Name, "{peer}") {
			return base, nil
		}
	} else {
		if (updates != nil && !*updates) || (sync != nil && !*sync) {
			return nil, fmt.Errorf("independent PostgreSQL databases require lease updates and synchronization")
		}
		if !strings.Contains(db.CredentialsSecretRef.Name, "{peer}") {
			return nil, fmt.Errorf("independent PostgreSQL databases require {peer} in credentialsSecretRef.name")
		}
	}
	dbs := peerLeaseDBs(db, ha, replicas)
	if dbs[0].CredentialsSecretRef.Name == dbs[1].CredentialsSecretRef.Name {
		return nil, fmt.Errorf("expanded credential Secret names must be distinct")
	}
	for _, d := range dbs {
		if len(d.Name) > 63 {
			return nil, fmt.Errorf("expanded PostgreSQL name exceeds 63 bytes")
		}
	}
	return peerRenderer{base, dbs, ha.Peers}, nil
}

func peerLeaseDBs(db *keav1alpha1.DatabaseConfig, ha *keav1alpha1.HAConfig, replicas *int32) []*keav1alpha1.DatabaseConfig {
	if db == nil || db.Type != keav1alpha1.DatabaseTypePostgreSQL || db.CredentialsSecretRef == nil || !strings.Contains(db.CredentialsSecretRef.Name, "{peer}") || ha == nil || len(ha.Peers) != 2 || replicas == nil || *replicas != 2 {
		return nil
	}
	var out []*keav1alpha1.DatabaseConfig
	for _, p := range ha.Peers {
		d := db.DeepCopy()
		d.Name = strings.ReplaceAll(d.Name, "{peer}", p.Name)
		d.CredentialsSecretRef.Name = strings.ReplaceAll(d.CredentialsSecretRef.Name, "{peer}", p.Name)
		out = append(out, d)
	}
	return out
}

type peerRenderer struct {
	base haConfigRenderer

	dbs   []*keav1alpha1.DatabaseConfig
	peers []keav1alpha1.HAPeer
}

func (p peerRenderer) RenderJSONWithServerName(name string) ([]byte, error) {
	for i, peer := range p.peers {
		if peer.Name == name {
			_, user, password := dbCredentialEnvVars(fmt.Sprintf("KEA_LEASE_DB_%d", i), p.dbs[i])
			creds := kea.DBCredentials{User: user, Password: password}
			switch base := p.base.(type) {
			case *kea.Dhcp4ConfigRenderer:
				r := *base
				r.Spec = base.Spec.DeepCopy()
				r.Spec.LeaseDatabase = p.dbs[i]
				r.LeaseDBCreds = creds
				return r.RenderJSONWithServerName(name)
			case *kea.Dhcp6ConfigRenderer:
				r := *base
				r.Spec = base.Spec.DeepCopy()
				r.Spec.LeaseDatabase = p.dbs[i]
				r.LeaseDBCreds = creds
				return r.RenderJSONWithServerName(name)
			default:
				return nil, fmt.Errorf("unsupported renderer %T", base)
			}
		}
	}
	return nil, fmt.Errorf("unknown DHCP peer %q", name)
}

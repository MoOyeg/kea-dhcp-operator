/*
Copyright 2024.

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

package resources

import "fmt"

// Standard Kubernetes recommended labels.
const (
	LabelApp       = "app.kubernetes.io/name"
	LabelInstance  = "app.kubernetes.io/instance"
	LabelComponent = "app.kubernetes.io/component"
	LabelManagedBy = "app.kubernetes.io/managed-by"
	LabelPartOf    = "app.kubernetes.io/part-of"
	ManagedByValue = "kea-operator"
	PartOfValue    = "kea-dhcp"
)

// Kea component names.
const (
	ComponentDhcp4     = "dhcp4"
	ComponentDhcp6     = "dhcp6"
	ComponentCtrlAgent = "ctrl-agent"
	ComponentDdns      = "ddns"
)

// Shared literal values used across resource builders.
const (
	capabilityAll     = "ALL"
	kindRoute         = "Route"
	fieldKind         = "kind"
	fieldName         = "name"
	portNameStorkProm = "stork-prom"
	portNameHTTP      = "http"
	valueTrue         = "true"
)

// ConfigMapName returns the conventional ConfigMap name for a given CR and component.
func ConfigMapName(crName, component string) string {
	return fmt.Sprintf("%s-%s", crName, component)
}

// ConfigSecretName returns the name of the operator-owned Secret that holds
// the configuration of a component whose credentials are rendered into it.
func ConfigSecretName(crName, component string) string {
	return fmt.Sprintf("%s-%s-config", crName, component)
}

// HAConfigSecretName returns the per-ordinal configuration Secret name of an
// HA component whose credentials are rendered into its configuration.
func HAConfigSecretName(crName, component string, ordinal int) string {
	return fmt.Sprintf("%s-%s-config-%d", crName, component, ordinal)
}

// HAConfigMapRevisionName returns the name of one ordinal's ConfigMap for
// one configuration revision. Each revision gets new objects, written in full
// before the StatefulSet switches to them, so a pod (old or new) always reads
// one complete revision.
func HAConfigMapRevisionName(crName, component string, ordinal int, revision string) string {
	return fmt.Sprintf("%s-%s-%d-%s", crName, component, ordinal, revision)
}

// HAConfigSecretRevisionName is HAConfigMapRevisionName for the
// configuration Secret that holds the rendered credentials. The name also
// carries the credentials revision the Secret was rendered from, so a
// rotation gets new objects and the pods that have not taken it keep reading
// the credentials they started with.
func HAConfigSecretRevisionName(crName, component string, ordinal int, revision, credentials string) string {
	return fmt.Sprintf("%s-%s-config-%d-%s-%s", crName, component, ordinal, revision, credentials)
}

// ConfigMapRevisionName returns the name of a standalone DHCP server's
// ConfigMap for one configuration revision. Like the HA objects, each
// revision gets its own object: a pod only ever mounts the configuration its
// pod template names, whatever the operator renders later.
func ConfigMapRevisionName(crName, component, revision string) string {
	return fmt.Sprintf("%s-%s-%s", crName, component, revision)
}

// ConfigSecretRevisionName is ConfigMapRevisionName for the configuration
// Secret; see HAConfigSecretRevisionName for the credentials revision.
func ConfigSecretRevisionName(crName, component, revision, credentials string) string {
	return fmt.Sprintf("%s-%s-config-%s-%s", crName, component, revision, credentials)
}

// ShortRevision returns the part of a configuration hash used in staged
// object names.
func ShortRevision(configHash string) string {
	if len(configHash) > 10 {
		return configHash[:10]
	}
	return configHash
}

// ConfigSecretMode is the file mode of configuration files mounted from a
// configuration Secret: readable by the Kea and Stork agent containers' users
// (both run as root in the shipped images) and nobody else.
const ConfigSecretMode int32 = 0o440

// DeploymentName returns the conventional Deployment name for a given CR and component.
func DeploymentName(crName, component string) string {
	return fmt.Sprintf("%s-%s", crName, component)
}

// ServiceName returns the conventional Service name for a given CR and component.
func ServiceName(crName, component string) string {
	return fmt.Sprintf("%s-%s", crName, component)
}

// PerPodServiceName returns the Service name for a specific StatefulSet pod ordinal.
// These per-pod Services have stable ClusterIPs that survive pod restarts, unlike
// the headless Service which resolves to ephemeral pod IPs.
func PerPodServiceName(crName, component string, ordinal int) string {
	return fmt.Sprintf("%s-%s-%d", crName, component, ordinal)
}

// ServiceAccountName returns the conventional ServiceAccount name for a given CR.
func ServiceAccountName(crName string) string {
	return fmt.Sprintf("%s-kea", crName)
}

// StorkMetricsServiceName returns the Service name for Stork metrics/agent endpoints.
func StorkMetricsServiceName(crName, component string) string {
	return fmt.Sprintf("%s-%s-stork", crName, component)
}

// StorkAdminSecretName returns the Secret name for Stork admin credentials.
func StorkAdminSecretName(crName string) string {
	return fmt.Sprintf("%s-stork-admin", crName)
}

// StorkServerTokenSecretName returns the Secret name for the Stork server agent token.
func StorkServerTokenSecretName(crName string) string {
	return fmt.Sprintf("%s-stork-server-token", crName)
}

// CommonLabels returns the set of standard Kubernetes labels applied to all
// resources owned by a given CR and component.
func CommonLabels(crName, component string) map[string]string {
	return map[string]string{
		LabelApp:       "kea",
		LabelInstance:  crName,
		LabelComponent: component,
		LabelManagedBy: ManagedByValue,
		LabelPartOf:    PartOfValue,
	}
}

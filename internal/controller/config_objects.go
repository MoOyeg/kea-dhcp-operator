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
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// The DHCP servers keep their rendered configuration in objects named after
// what is in them: the configuration revision and, for the Secret that holds
// rendered credentials, the credentials revision. The operator writes the
// objects of the revisions it renders now and never changes any other, so:
//
//   - a pod only ever reads the configuration its pod template names. A pod
//     whose template is held back (see decideTemplateHold) or whose
//     credentials rollout is held back (see decideCredentialRollout) finds the
//     same file after a container restart or a pod replacement as on its
//     first start, whatever the operator has rendered since;
//   - the fixed-name objects of earlier releases (<cr>-<component> and
//     <cr>-<component>-config) are left exactly as that release wrote them
//     for as long as a pod template or a pod mounts them;
//   - collectStaleConfigs removes what nothing references any more.

// withCredentialsLabel returns a copy of labels marking a staged
// configuration Secret with the credentials revision rendered into it.
func withCredentialsLabel(labels map[string]string, credentials string) map[string]string {
	out := make(map[string]string, len(labels)+1)
	for k, v := range labels {
		out[k] = v
	}
	out[resources.CredentialsRevisionLabel] = credentials
	return out
}

// writeStandaloneConfig writes a standalone DHCP server's configuration under
// the names of its revision and returns the configuration hash. The ConfigMap
// keeps the placeholder configuration (the hash is taken from it, so a
// credential rotation is governed by the credentials revision, not by a
// configuration change). When credentials are referenced, the same
// configuration with the credentials rendered in also goes into an
// operator-owned Secret, which the pods mount; its name carries the revision
// of the credentials that creds read together with their values.
func writeStandaloneConfig(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object,
	component string, labels map[string]string, configJSON []byte, creds credentialSnapshot) (string, error) {
	hash := kea.ComputeHash(configJSON)
	rev := resources.ShortRevision(hash)
	fileName := resources.ConfigFileName(component)
	staged := withConfigRevision(labels, rev)
	cm := &corev1.ConfigMap{
		ObjectMeta: resources.ConfigMapMeta(resources.ConfigMapRevisionName(owner.GetName(), component, rev), owner.GetNamespace(), staged),
		Data:       map[string]string{fileName: string(configJSON)},
	}
	if err := reconcileResource(ctx, c, scheme, owner, cm); err != nil {
		return "", fmt.Errorf("writing ConfigMap: %w", err)
	}
	if creds.values != nil {
		cred := resources.ShortRevision(creds.revision)
		if err := writeConfigSecret(ctx, c, scheme, owner,
			resources.ConfigSecretRevisionName(owner.GetName(), component, rev, cred), fileName, configJSON, creds.values,
			withCredentialsLabel(staged, cred)); err != nil {
			return "", err
		}
	}
	return hash, nil
}

// standaloneConfigSecret returns the configuration Secret a standalone pod
// template names for a configuration hash and the credentials revision its
// pods run, or "" when the server references no credentials and mounts its
// ConfigMap.
func standaloneConfigSecret(crName, component, configHash, appliedCredentials string) string {
	if appliedCredentials == "" {
		return ""
	}
	return resources.ConfigSecretRevisionName(crName, component, resources.ShortRevision(configHash),
		resources.ShortRevision(appliedCredentials))
}

// haConfigSecrets returns the per-ordinal configuration Secrets an HA pod
// template names; nil when the server references no credentials.
func haConfigSecrets(crName, component, configHash, appliedCredentials string, replicas int32) map[int]string {
	if appliedCredentials == "" {
		return nil
	}
	rev, cred := resources.ShortRevision(configHash), resources.ShortRevision(appliedCredentials)
	names := make(map[int]string, int(replicas))
	for i := 0; i < int(replicas); i++ {
		names[i] = resources.HAConfigSecretRevisionName(crName, component, i, rev, cred)
	}
	return names
}

// settleCredentialHold confirms a credentials hold against the workload it
// would apply to. Holding back a rotation means the pods keep reading the
// configuration Secret of the credentials they run, and only the pods'
// current template can vouch that this Secret exists: the operator cannot
// write it again, because it no longer has those credentials. So the hold
// stands when the template is kept as it is (hold.keep), or when the template
// already mounts every Secret in held, the Secrets of the applied revision.
// Otherwise the pods are about to restart with a template that needs Secrets
// nobody can produce (a template of an earlier release being replaced), and
// the rotation is rolled out with that restart instead.
func settleCredentialHold(r credentialRollout, hold templateHold, existing client.Object, held []string) credentialRollout {
	if r.pending == "" || hold.keep != nil {
		return r
	}
	mounted := map[string]bool{}
	if tmpl := podTemplate(existing); tmpl != nil {
		for _, v := range tmpl.Spec.Volumes {
			if v.Secret != nil {
				mounted[v.Secret.SecretName] = true
			}
		}
	}
	for _, name := range held {
		if !mounted[name] {
			return credentialRollout{stamp: r.pending, applied: r.pending}
		}
	}
	return r
}

// missingHeldConfig returns the configuration objects that the pod template
// of a held workload mounts and that no longer exist ("ConfigMap name" or
// "Secret name", sorted). The operator cannot write them again: they hold the
// configuration of an earlier release or credentials it no longer has. The
// running pods are unaffected, but a pod that is replaced cannot start, so
// the hold reports them (see reportHolds). Objects are read without the
// cache, as a stale cache must not report an object as gone.
func missingHeldConfig(ctx context.Context, c client.Reader, existing client.Object, crName, component string,
	rollout credentialRollout, hold templateHold) ([]string, error) {
	tmpl := podTemplate(existing)
	if tmpl == nil || (rollout.pending == "" && hold.keep == nil) {
		return nil, nil
	}
	prefix := crName + "-" + component
	var missing []string
	for _, v := range tmpl.Spec.Volumes {
		var obj client.Object
		var kind, name string
		switch {
		case v.ConfigMap != nil:
			obj, kind, name = &corev1.ConfigMap{}, "ConfigMap", v.ConfigMap.Name
		case v.Secret != nil:
			obj, kind, name = &corev1.Secret{}, "Secret", v.Secret.SecretName
		default:
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: existing.GetNamespace()}, obj)
		if apierrors.IsNotFound(err) {
			missing = append(missing, kind+" "+name)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading %s %s mounted by held pods: %w", kind, name, err)
		}
	}
	sort.Strings(missing)
	return missing, nil
}

// reasonHeldConfigMissing is the reason of a pending condition, and of the
// event, for held pods that mount configuration objects that no longer exist.
const reasonHeldConfigMissing = "HeldConfigurationMissing"

// reportHolds reports a template hold and a credentials hold on the
// conditions (reportRestartPending, reportCredentialRollout). When the held
// pods mount configuration objects that no longer exist (missing, from
// missingHeldConfig), the pending conditions say that those pods cannot be
// replaced as they are. The operator does not end the hold by itself: the
// running pods still serve, and restarting them is what the hold leaves to
// the user. A Warning event is sent when this is first reported or the
// missing objects change, not on every reconcile.
func reportHolds(conditions *[]keav1alpha1.ConditionStatus, recorder record.EventRecorder, owner runtime.Object,
	rollout credentialRollout, hold templateHold, missing []string) {
	pending := []string{keav1alpha1.ConditionTypeRestartPending, keav1alpha1.ConditionTypeCredentialsRolloutPending}
	names := strings.Join(missing, ", ")
	announced := false
	for _, condType := range pending {
		if c := findCondition(*conditions, condType); c != nil && c.Reason == reasonHeldConfigMissing && strings.Contains(c.Message, "("+names+")") {
			announced = true
		}
	}
	reportRestartPending(conditions, hold)
	reportCredentialRollout(conditions, rollout)
	if len(missing) == 0 {
		return
	}
	reported := false
	for _, condType := range pending {
		c := findCondition(*conditions, condType)
		if c == nil || c.Status != string(metav1.ConditionTrue) {
			continue
		}
		setCondition(conditions, condType, c.Status, reasonHeldConfigMissing, fmt.Sprintf(
			"The pods still run, but their pod template mounts configuration that no longer exists (%s) and that the operator cannot write again, "+
				"so a pod that is replaced will not start until the restart is approved. %s", names, c.Message))
		reported = true
	}
	if reported && !announced {
		recorder.Eventf(owner, corev1.EventTypeWarning, reasonHeldConfigMissing,
			"Held pods mount configuration that no longer exists and cannot be replaced until the restart is approved: %s", names)
	}
}

// secretNames flattens the configuration Secret names a template mounts.
func secretNames(standalone string, perOrdinal map[int]string) []string {
	var names []string
	if standalone != "" {
		names = append(names, standalone)
	}
	for _, name := range perOrdinal {
		names = append(names, name)
	}
	return names
}

// keptConfigRevisions are the revisions a reconcile keeps staged: the
// configuration it rendered, and the credentials the pods run and the ones
// the referenced Secrets are at now.
func keptConfigRevisions(configHash string, rollout credentialRollout, creds credentialSnapshot, hold templateHold) keptRevisions {
	return keptRevisions{
		heldTemplate: hold.keep != nil,
		config:       resources.ShortRevision(configHash),
		credentials: []string{
			resources.ShortRevision(rollout.applied),
			resources.ShortRevision(creds.revision),
		},
	}
}

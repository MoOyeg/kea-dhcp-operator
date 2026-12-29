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

package controller

import (
	"context"
	"fmt"
	"regexp"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// withConfigRevision returns a copy of labels marking a staged object with
// its configuration revision.
func withConfigRevision(labels map[string]string, rev string) map[string]string {
	out := make(map[string]string, len(labels)+1)
	for k, v := range labels {
		out[k] = v
	}
	out[resources.ConfigRevisionLabel] = rev
	return out
}

// recordConfigRevision records on the workload object which configuration
// revision its template references and, when that changes, which one it
// replaced. The previous revision's objects are kept (collectStaleConfigs),
// so the revision of the workload before the last configuration change can
// still start: for a pod the workload controller creates from it, or for a
// manual "rollout undo" while the operator is not running.
func recordConfigRevision(workload client.Object, existing client.Object, rev string) {
	previous := ""
	if existing != nil {
		anns := existing.GetAnnotations()
		previous = anns[resources.PreviousConfigRevisionAnnotation]
		if current := anns[resources.ConfigRevisionAnnotation]; current != "" && current != rev {
			previous = current
		}
	}
	owned := map[string]string{resources.ConfigRevisionAnnotation: rev}
	if previous != "" {
		owned[resources.PreviousConfigRevisionAnnotation] = previous
	}
	mergeOperatorAnnotations(workload, owned)
}

// reader returns the uncached reader for pods.
func (r *KeaDhcp4ServerReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// reader returns the uncached reader for pods.
func (r *KeaDhcp6ServerReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// keptRevisions are the revisions this reconcile works with. Their objects
// are kept even when nothing mounts them yet: a configuration rendered for a
// workload whose pod template is held back stays staged until the hold ends.
type keptRevisions struct {
	// config is the configuration revision rendered by this reconcile.
	config string
	// credentials are the (shortened) credentials revisions in use: the one
	// the pods run and the one the referenced Secrets are at now.
	credentials []string
	// heldTemplate is true while the pod template of an earlier release is
	// kept as it is. Nothing that release wrote under fixed names is removed
	// then, mounted or not.
	heldTemplate bool
}

// rolloutSettled reports whether the workload controller creates pods from
// the workload's current pod template only. While a rollout is in progress
// it still creates them from the revision being replaced: a Deployment keeps
// the old ReplicaSet scaled up until the new pod is available, and a
// StatefulSet recreates a pod the rolling update has not reached yet from its
// current revision. A rollout that never finishes (the new pods fail) leaves
// that state in place for as long as it takes.
func rolloutSettled(workload client.Object) bool {
	switch w := workload.(type) {
	case *appsv1.Deployment:
		want := int32(1)
		if w.Spec.Replicas != nil {
			want = *w.Spec.Replicas
		}
		st := w.Status
		// Every pod is of the new ReplicaSet and available: the old
		// ReplicaSets have been scaled to zero.
		return st.ObservedGeneration >= w.Generation && st.Replicas == st.UpdatedReplicas &&
			st.UpdatedReplicas >= want && st.AvailableReplicas >= want
	case *appsv1.StatefulSet:
		st := w.Status
		return st.ObservedGeneration >= w.Generation && st.UpdateRevision != "" && st.CurrentRevision == st.UpdateRevision
	}
	return false
}

// collectStaleConfigs deletes the configuration ConfigMaps and Secrets of a
// DHCP server that nothing can still use. It decides by reference, never by
// age. Kept are:
//
//   - every object the workload's pod template mounts, which for a held
//     template are the objects of the release that rendered it;
//   - everything, for as long as a rollout is in progress (rolloutSettled):
//     until it finishes the workload controller can still create pods from
//     the revision being replaced, whether or not one exists right now;
//   - every object a live pod of the server mounts (pods are read without the
//     cache, which only holds Stork agent pods), so a pod that is still
//     terminating keeps what it started with;
//   - the objects of the revisions in keep and of the workload's recorded
//     current and previous configuration revision. A configuration Secret
//     additionally has to carry one of the credentials revisions in keep:
//     the Secret of credentials that were rotated out is not kept once the
//     rollout that replaced it has finished and no pod mounts it.
//
// Everything else that this CR controls and that is a configuration object
// (staged under a revision, or under the fixed names of earlier releases) is
// removed; the fixed-name objects only once the template of the release that
// wrote them is no longer held (keep.heldTemplate). Failures are logged and
// retried on the next reconcile; they never fail the reconcile, and when the
// pods cannot be listed nothing is removed.
func collectStaleConfigs(ctx context.Context, c client.Client, pods client.Reader, owner client.Object,
	component string, workload client.Object, keep keptRevisions) {
	logger := log.FromContext(ctx)
	if !rolloutSettled(workload) {
		return
	}
	keepNames := map[string]bool{}
	addVolumes := func(volumes []corev1.Volume) {
		for _, v := range volumes {
			if v.ConfigMap != nil {
				keepNames["cm/"+v.ConfigMap.Name] = true
			}
			if v.Secret != nil {
				keepNames["secret/"+v.Secret.SecretName] = true
			}
		}
	}
	if tmpl := podTemplate(workload); tmpl != nil {
		addVolumes(tmpl.Spec.Volumes)
	}
	keepRevs := map[string]bool{keep.config: true}
	for _, key := range []string{resources.ConfigRevisionAnnotation, resources.PreviousConfigRevisionAnnotation} {
		if rev := workload.GetAnnotations()[key]; rev != "" {
			keepRevs[rev] = true
		}
	}
	keepCreds := map[string]bool{}
	for _, cred := range keep.credentials {
		if cred != "" {
			keepCreds[cred] = true
		}
	}

	selector := client.MatchingLabels(resources.CommonLabels(owner.GetName(), component))
	stale := staleConfigObjects(owner, component)
	cms := &corev1.ConfigMapList{}
	secrets := &corev1.SecretList{}
	if err := c.List(ctx, cms, client.InNamespace(owner.GetNamespace()), selector); err != nil {
		logger.Error(err, "listing ConfigMaps for configuration cleanup; will retry")
		return
	}
	if err := c.List(ctx, secrets, client.InNamespace(owner.GetNamespace()), selector); err != nil {
		logger.Error(err, "listing Secrets for configuration cleanup; will retry")
		return
	}
	candidates := func() []client.Object {
		var out []client.Object
		for i := range cms.Items {
			if stale(&cms.Items[i], "cm/", keepNames, keepRevs, nil, keep.heldTemplate) {
				out = append(out, &cms.Items[i])
			}
		}
		for i := range secrets.Items {
			if stale(&secrets.Items[i], "secret/", keepNames, keepRevs, keepCreds, keep.heldTemplate) {
				out = append(out, &secrets.Items[i])
			}
		}
		return out
	}
	// The pods are only read, without the cache, when there is something
	// they could still be using.
	if len(candidates()) == 0 {
		return
	}
	podList := &corev1.PodList{}
	if err := pods.List(ctx, podList, client.InNamespace(owner.GetNamespace()), selector); err != nil {
		logger.Error(err, "listing pods before removing stale configuration revisions; will retry")
		return
	}
	for i := range podList.Items {
		addVolumes(podList.Items[i].Spec.Volumes)
	}
	for _, obj := range candidates() {
		if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			logger.Error(err, "removing a stale configuration revision; will retry", "name", obj.GetName())
			continue
		}
		logger.Info("removed a configuration revision no longer in use", "name", obj.GetName())
	}
}

// staleConfigObjects returns a predicate for configuration objects of this
// server that nothing keeps. It only ever matches objects the CR controls
// that are not mounted (keepNames), and among those:
//
//   - staged objects (with a revision label) of a revision outside keepRevs;
//     for a Secret (keepCreds non-nil) also those rendered from credentials
//     outside keepCreds, or by a release that did not record them;
//   - the fixed-name objects of earlier releases: the standalone ConfigMap
//     and Secret (<cr>-<component>, <cr>-<component>-config) and the in-place
//     per-ordinal ones (<cr>-<component>-<ordinal>,
//     <cr>-<component>-config-<ordinal>), unless keepLegacy is set.
func staleConfigObjects(owner client.Object, component string) func(client.Object, string, map[string]bool, map[string]bool, map[string]bool, bool) bool {
	legacy := regexp.MustCompile(fmt.Sprintf(`^%s-%s(-config)?(-[0-9]+)?$`, regexp.QuoteMeta(owner.GetName()), regexp.QuoteMeta(component)))
	return func(obj client.Object, kind string, keepNames, keepRevs, keepCreds map[string]bool, keepLegacy bool) bool {
		if !metav1.IsControlledBy(obj, owner) || keepNames[kind+obj.GetName()] {
			return false
		}
		if rev, staged := obj.GetLabels()[resources.ConfigRevisionLabel]; staged {
			if !keepRevs[rev] {
				return true
			}
			return keepCreds != nil && !keepCreds[obj.GetLabels()[resources.CredentialsRevisionLabel]]
		}
		return !keepLegacy && legacy.MatchString(obj.GetName())
	}
}

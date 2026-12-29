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
	"reflect"
	"sort"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// The credentials of the hosts database before and after a rotation.
const (
	firstPassword  = "first-password"
	secondPassword = "second-password"
)

// mountedConfigSecret returns the Secret the Deployment of a component mounts
// as its configuration, or "" when it mounts a ConfigMap.
func mountedConfigSecret(t *testing.T, c client.Client, crName, component string) string {
	t.Helper()
	d := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: resources.DeploymentName(crName, component), Namespace: testNamespaceDefault}, d); err != nil {
		t.Fatalf("getting Deployment: %v", err)
	}
	for _, v := range d.Spec.Template.Spec.Volumes {
		if v.Name == resources.ConfigVolumeName && v.Secret != nil {
			return v.Secret.SecretName
		}
	}
	return ""
}

// renderedConfigMap returns the ConfigMap that holds the placeholder
// configuration of a component: revision-specific for the DHCP servers, the
// fixed name for the Control Agent and DHCP-DDNS.
func renderedConfigMap(d *appsv1.Deployment, crName, component string) string {
	if component == resources.ComponentDhcp4 || component == resources.ComponentDhcp6 {
		return resources.ConfigMapRevisionName(crName, component,
			resources.ShortRevision(d.Spec.Template.Annotations[resources.ConfigHashAnnotation]))
	}
	return resources.ConfigMapName(crName, component)
}

// configObjectPrints returns a fingerprint (resourceVersion and content) of
// every ConfigMap and Secret in the test namespace, by kind and name.
func configObjectPrints(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	ctx := context.Background()
	out := map[string]string{}
	cms := &corev1.ConfigMapList{}
	if err := c.List(ctx, cms, client.InNamespace(testNamespaceDefault)); err != nil {
		t.Fatal(err)
	}
	for _, cm := range cms.Items {
		out["cm/"+cm.Name] = fmt.Sprintf("%s %v %v", cm.ResourceVersion, cm.Labels, cm.Data)
	}
	secrets := &corev1.SecretList{}
	if err := c.List(ctx, secrets, client.InNamespace(testNamespaceDefault)); err != nil {
		t.Fatal(err)
	}
	for _, s := range secrets.Items {
		out["secret/"+s.Name] = fmt.Sprintf("%s %v %s", s.ResourceVersion, s.Labels, s.Data)
	}
	return out
}

// countingDeletes records every object deleted through the client.
func countingDeletes(deleted *[]string) interceptor.Funcs {
	return interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			*deleted = append(*deleted, obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	}
}

// configVolumeSources returns the ConfigMaps and Secrets a pod template
// mounts as Kea configuration (the standalone volume, or one per HA ordinal).
func configVolumeSources(tmpl *corev1.PodTemplateSpec) (configMaps, secrets []string) {
	for _, v := range tmpl.Spec.Volumes {
		if !strings.HasPrefix(v.Name, resources.ConfigVolumeName) {
			continue
		}
		if v.ConfigMap != nil {
			configMaps = append(configMaps, v.ConfigMap.Name)
		}
		if v.Secret != nil {
			secrets = append(secrets, v.Secret.SecretName)
		}
	}
	sort.Strings(configMaps)
	sort.Strings(secrets)
	return configMaps, secrets
}

// podMounting returns a pod of the DHCPv4 test server that mounts the given
// configuration Secrets, as a pod not replaced yet would.
func podMounting(name string, secrets ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespaceDefault,
		Labels: resources.CommonLabels(testDhcp4CR, testComponent4)}}
	for i, s := range secrets {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: fmt.Sprintf("%s-%d", resources.ConfigVolumeName, i),
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: s}}})
	}
	return pod
}

// An upgrade to this release renders a different configuration (the probe
// control socket) for every server. The pods it leaves alone, because they
// keep memfile leases in pod-local storage, must keep finding the
// configuration they started with: nothing their template mounts is written,
// the new configuration is staged under its own names, and repeated
// reconciles neither rewrite nor remove anything. Releasing the hold moves
// the template to the staged objects and removes the fixed-name ones.
func TestUpgradeLeavesHeldConfigurationObjectsAlone(t *testing.T) {
	for name, cr := range legacyWorkloadFixtures() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			existing := rev5Objects(t, name)
			var held *corev1.PodTemplateSpec
			var workload client.Object
			for _, o := range existing {
				if tmpl := podTemplate(o); tmpl != nil {
					held, workload = tmpl.DeepCopy(), o
				}
			}
			var deleted []string
			cr = cr.DeepCopyObject().(client.Object)
			c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).
				WithStatusSubresource(&keav1alpha1.KeaDhcp4Server{}, &keav1alpha1.KeaDhcp6Server{}).
				WithInterceptorFuncs(countingDeletes(&deleted)).
				WithObjects(append(existing, cr)...).Build()
			var r interface {
				Reconcile(context.Context, ctrl.Request) (ctrl.Result, error)
			}
			switch cr.(type) {
			case *keav1alpha1.KeaDhcp4Server:
				r = &KeaDhcp4ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}
			case *keav1alpha1.KeaDhcp6Server:
				r = &KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}
			}
			reconcile := func() {
				t.Helper()
				if err := reconcileWith(r, cr.GetName()); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
			}

			before := configObjectPrints(t, c)
			reconcile()
			first := configObjectPrints(t, c)
			for obj, print := range before {
				if first[obj] != print {
					t.Errorf("the upgrade changed %s, which the held pods read on their next start:\nbefore %s\nafter  %s", obj, print, first[obj])
				}
			}
			if len(first) <= len(before) {
				t.Errorf("the configuration of this release was not staged next to the held one: %d objects before, %d after", len(before), len(first))
			}
			mountedCMs, _ := configVolumeSources(held)
			for _, cm := range mountedCMs {
				if _, ok := before["cm/"+cm]; !ok {
					t.Fatalf("fixture: the held template mounts %s, which the fixture lacks", cm)
				}
			}

			// Steady while held: no write, no removal, no churn.
			for range 3 {
				reconcile()
			}
			steady := configObjectPrints(t, c)
			if !reflect.DeepEqual(first, steady) {
				t.Errorf("repeated reconciles of a held workload kept writing configuration objects:\nfirst  %v\nsteady %v", first, steady)
			}
			if len(deleted) != 0 {
				t.Errorf("repeated reconciles of a held workload removed %v", deleted)
			}
			kept := workload.DeepCopyObject().(client.Object)
			if err := c.Get(ctx, client.ObjectKeyFromObject(workload), kept); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(podTemplate(kept), held) {
				t.Fatal("the upgrade changed the pod template of a held workload, which restarts its pods")
			}

			// Approving the restart applies this release's template, which
			// mounts the staged objects only.
			if err := c.Get(ctx, client.ObjectKeyFromObject(cr), cr); err != nil {
				t.Fatal(err)
			}
			cr.SetAnnotations(map[string]string{resources.ApproveRestartAnnotation: resources.TemplateRevision})
			if err := c.Update(ctx, cr); err != nil {
				t.Fatal(err)
			}
			reconcile()
			if len(deleted) != 0 {
				t.Errorf("%v removed before the approved rollout finished", deleted)
			}
			finishRollouts(t, c)
			reconcile()
			got := workload.DeepCopyObject().(client.Object)
			if err := c.Get(ctx, client.ObjectKeyFromObject(workload), got); err != nil {
				t.Fatal(err)
			}
			nowCMs, _ := configVolumeSources(podTemplate(got))
			for _, cm := range nowCMs {
				if _, old := before["cm/"+cm]; old {
					t.Errorf("the released template still mounts %s of the earlier release", cm)
				}
				if !exists(t, c, &corev1.ConfigMap{}, cm) {
					t.Errorf("the released template mounts %s, which does not exist", cm)
				}
			}
			// No pod of the earlier template is left in this test, so the
			// fixed-name object it mounted has no user any more.
			if _, isDeployment := got.(*appsv1.Deployment); isDeployment {
				for _, cm := range mountedCMs {
					if exists(t, c, &corev1.ConfigMap{}, cm) {
						t.Errorf("%s of the earlier release was not removed after its last user went away", cm)
					}
				}
			}
		})
	}
}

// credentialHoldServer is a memfile server with a hosts database whose
// credential Secret holds firstPassword, reconciled once.
func credentialHoldServer(t *testing.T, ha bool, deleted *[]string) (*KeaDhcp4ServerReconciler, client.Client) {
	t.Helper()
	server := standaloneDhcp4Server()
	if ha {
		server = haDhcp4Server(2)
	}
	funcs := countingDeletes(deleted)
	objs := []client.Object{memfileWithHostsDB(server), credSecret(testCredSecret, "uid-1", firstPassword)}
	r, c := newDhcp4Reconciler(t, &funcs, objs...)
	if err := reconcileDhcp4(r); err != nil {
		t.Fatal(err)
	}
	return r, c
}

// secretsHold reports whether every named configuration Secret exists and
// renders the given hosts-database password.
func secretsHold(t *testing.T, c client.Client, names []string, password string) bool {
	t.Helper()
	for _, name := range names {
		s := &corev1.Secret{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: testNamespaceDefault}, s); err != nil {
			return false
		}
		if !strings.Contains(string(s.Data[resources.ConfigFileName(testComponent4)]), fmt.Sprintf("%q", password)) {
			return false
		}
	}
	return len(names) > 0
}

func pendingCredentials(t *testing.T, c client.Client) string {
	t.Helper()
	cond := conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeCredentialsRolloutPending)
	marker := resources.ApproveCredentialRolloutAnnotation + "="
	if cond == nil || cond.Status != condTrue || !strings.Contains(cond.Message, marker) {
		t.Fatalf("CredentialsRolloutPending = %+v, want True naming the approval annotation", cond)
	}
	return strings.Fields(cond.Message[strings.Index(cond.Message, marker)+len(marker):])[0]
}

// A rotation that is held back must not reach the pods by another way. The
// configuration Secret their template names keeps the credentials they
// started with, so a container restart or a pod replacement during the hold
// reads the same file; the rotated credentials are staged under another name.
// Approving the rollout moves the template to that Secret, and the old one is
// removed only when no pod mounts it any more.
func TestHeldCredentialRotationKeepsMountedSecret(t *testing.T) {
	for _, ha := range []bool{false, true} {
		name := subtestStandalone
		if ha {
			name = "ha"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			var deleted []string
			r, c := credentialHoldServer(t, ha, &deleted)
			_, _, tmpl := workloadState(t, c, ha)
			_, mounted := configVolumeSources(&tmpl)
			want := 1
			if ha {
				want = 2
			}
			if len(mounted) != want || !secretsHold(t, c, mounted, firstPassword) {
				t.Fatalf("the pods mount %v, want %d configuration Secrets with the first credentials", mounted, want)
			}
			held := configObjectPrints(t, c)

			rotateSecret(t, c, secondPassword)
			for range 3 {
				if err := reconcileDhcp4(r); err != nil {
					t.Fatal(err)
				}
			}
			pending := pendingCredentials(t, c)
			_, _, after := workloadState(t, c, ha)
			if !reflect.DeepEqual(tmpl, after) {
				t.Fatal("a held rotation changed the pod template")
			}
			now := configObjectPrints(t, c)
			for _, s := range mounted {
				if now["secret/"+s] != held["secret/"+s] {
					t.Errorf("the held rotation rewrote %s, which the pods read on their next start", s)
				}
			}
			var staged []string
			for obj := range now {
				if _, old := held[obj]; !old && strings.HasPrefix(obj, "secret/") {
					staged = append(staged, strings.TrimPrefix(obj, "secret/"))
				}
			}
			if len(staged) != want || !secretsHold(t, c, staged, secondPassword) {
				t.Errorf("the rotated credentials are staged in %v, want %d Secrets with the second credentials", staged, want)
			}
			if len(deleted) != 0 {
				t.Errorf("reconciles during the hold removed %v", deleted)
			}

			// A pod that has not been replaced yet keeps its Secrets through
			// the approved rollout.
			if err := c.Create(ctx, podMounting("not-replaced-yet", mounted...)); err != nil {
				t.Fatal(err)
			}
			finishRollouts(t, c)
			updateDhcp4Spec(t, c, func(s *keav1alpha1.KeaDhcp4Server) {
				s.Annotations = map[string]string{resources.ApproveCredentialRolloutAnnotation: pending}
			})
			if err := reconcileDhcp4(r); err != nil {
				t.Fatal(err)
			}
			_, _, rolled := workloadState(t, c, ha)
			_, nowMounted := configVolumeSources(&rolled)
			sort.Strings(staged)
			if !reflect.DeepEqual(nowMounted, staged) {
				t.Fatalf("after approval the pods mount %v, want the staged %v", nowMounted, staged)
			}
			if !secretsHold(t, c, mounted, firstPassword) {
				t.Error("the Secrets of the previous credentials were removed while a pod still mounts them")
			}
			if err := c.Delete(ctx, podMounting("not-replaced-yet")); err != nil {
				t.Fatal(err)
			}
			if err := reconcileDhcp4(r); err != nil {
				t.Fatal(err)
			}
			for _, s := range mounted {
				if exists(t, c, &corev1.Secret{}, s) {
					t.Errorf("%s of the previous credentials was not removed after its last pod went away", s)
				}
			}
			if !secretsHold(t, c, staged, secondPassword) {
				t.Error("the Secrets the pods mount were removed")
			}
		})
	}
}

// asRevision5 rewrites the standalone workload the way v0.0.40 left it: an
// older template that mounts the fixed-name configuration Secret, which that
// release wrote with the credentials of the time.
func asRevision5(t *testing.T, c client.Client) corev1.PodTemplateSpec {
	t.Helper()
	ctx := context.Background()
	d := &appsv1.Deployment{}
	if err := c.Get(ctx, workloadKey(), d); err != nil {
		t.Fatal(err)
	}
	server := getDhcp4(t, c)
	owner := []metav1.OwnerReference{*metav1.NewControllerRef(server, keav1alpha1.GroupVersion.WithKind("KeaDhcp4Server"))}
	labels := resources.CommonLabels(testDhcp4CR, testComponent4)
	file := resources.ConfigFileName(testComponent4)
	legacyName := resources.ConfigSecretName(testDhcp4CR, testComponent4)
	for _, obj := range []client.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: resources.ConfigMapName(testDhcp4CR, testComponent4), Namespace: testNamespaceDefault,
			Labels: labels, OwnerReferences: owner}, Data: map[string]string{file: `{"Dhcp4": {}}`}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: legacyName, Namespace: testNamespaceDefault,
			Labels: labels, OwnerReferences: owner}, Data: map[string][]byte{file: []byte(`{"Dhcp4": {"hosts-database": {"password": "` + firstPassword + `"}}}`)}},
	} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	delete(d.Annotations, resources.ConfigRevisionAnnotation)
	d.Annotations[resources.TemplateRevisionAnnotation] = "5"
	tmpl := &d.Spec.Template
	tmpl.Spec.Containers[0].Command[len(tmpl.Spec.Containers[0].Command)-1] += legacyMarker
	for i, v := range tmpl.Spec.Volumes {
		if v.Name == resources.ConfigVolumeName {
			tmpl.Spec.Volumes[i].Secret.SecretName = legacyName
		}
	}
	if err := c.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	return *tmpl.DeepCopy()
}

// A workload of an earlier release that is held for both reasons keeps its
// fixed-name Secret untouched through a rotation. When its template is then
// replaced for a reason of its own (here a spec change), the pods restart
// with a template that names a revision-specific Secret, and the only one
// the operator can produce holds the current credentials: the rotation rolls
// out with that restart instead of pointing the pods at a Secret that never
// existed.
func TestReleasedLegacyTemplateTakesCurrentCredentials(t *testing.T) {
	var deleted []string
	r, c := credentialHoldServer(t, false, &deleted)
	legacyTmpl := asRevision5(t, c)
	legacySecret := resources.ConfigSecretName(testDhcp4CR, testComponent4)
	if err := reconcileDhcp4(r); err != nil {
		t.Fatal(err)
	}
	before := configObjectPrints(t, c)

	rotateSecret(t, c, secondPassword)
	for range 2 {
		if err := reconcileDhcp4(r); err != nil {
			t.Fatal(err)
		}
	}
	pendingCredentials(t, c)
	if _, _, tmpl := workloadState(t, c, false); !reflect.DeepEqual(tmpl, legacyTmpl) {
		t.Fatal("the held template of the earlier release was changed")
	}
	now := configObjectPrints(t, c)
	for _, obj := range []string{"secret/" + legacySecret, "cm/" + resources.ConfigMapName(testDhcp4CR, testComponent4)} {
		if now[obj] != before[obj] || now[obj] == "" {
			t.Errorf("%s of the earlier release was changed or removed during the hold", obj)
		}
	}

	// A spec change that leaves the configuration alone releases the template.
	updateDhcp4Spec(t, c, func(s *keav1alpha1.KeaDhcp4Server) {
		s.Spec.Container.ImagePullPolicy = corev1.PullAlways
		s.Generation++
	})
	if err := reconcileDhcp4(r); err != nil {
		t.Fatal(err)
	}
	annotations, meta, tmpl := workloadState(t, c, false)
	_, mounted := configVolumeSources(&tmpl)
	if len(mounted) != 1 || mounted[0] == legacySecret || !secretsHold(t, c, mounted, secondPassword) {
		t.Fatalf("the released template mounts %v, want one revision-specific Secret with the current credentials", mounted)
	}
	if annotations[resources.CredentialsRevisionAnnotation] == "" ||
		annotations[resources.CredentialsRevisionAnnotation] != meta[resources.AppliedCredentialsRevisionAnnotation] {
		t.Errorf("credentials revision: template %v, object %v", annotations, meta)
	}
	if cond := conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeCredentialsRolloutPending); cond == nil || cond.Status != condFalse {
		t.Errorf("CredentialsRolloutPending = %+v, want False once the pods take the current credentials", cond)
	}
	finishRollouts(t, c)
	if err := reconcileDhcp4(r); err != nil {
		t.Fatal(err)
	}
	if exists(t, c, &corev1.Secret{}, legacySecret) {
		t.Error("the fixed-name Secret was not removed after its last user went away")
	}
}

func TestSettleCredentialHold(t *testing.T) {
	mounting := func(secrets ...string) *appsv1.Deployment {
		d := &appsv1.Deployment{}
		for _, s := range secrets {
			d.Spec.Template.Spec.Volumes = append(d.Spec.Template.Spec.Volumes,
				corev1.Volume{VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: s}}})
		}
		return d
	}
	const running, rotated = "rev-a", "rev-b"
	held := credentialRollout{stamp: running, applied: running, pending: rotated}
	rolled := credentialRollout{stamp: rotated, applied: rotated}
	for name, tc := range map[string]struct {
		in       credentialRollout
		hold     templateHold
		existing client.Object
		secrets  []string
		want     credentialRollout
	}{
		"nothing pending":                         {in: rolled, existing: mounting(), secrets: []string{"s"}, want: rolled},
		"template kept as it is":                  {in: held, hold: templateHold{keep: &corev1.PodTemplateSpec{}}, existing: mounting("legacy"), secrets: []string{"s"}, want: held},
		"template mounts the held Secrets":        {in: held, existing: mounting("s-0", "s-1", "tls"), secrets: []string{"s-0", "s-1"}, want: held},
		"template mounts only some held Secrets":  {in: held, existing: mounting("s-0"), secrets: []string{"s-0", "s-1"}, want: rolled},
		"template of an earlier release replaced": {in: held, existing: mounting("legacy"), secrets: []string{"s"}, want: rolled},
	} {
		t.Run(name, func(t *testing.T) {
			if got := settleCredentialHold(tc.in, tc.hold, tc.existing, tc.secrets); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The values and the revision come from one read of each Secret. A rotation
// that lands while the operator works can therefore never put the values of
// one revision into the Secret named after another.
func TestReadCredentialsIsOneConsistentRead(t *testing.T) {
	ctx := context.Background()
	gets := 0
	var rotate func(c client.WithWatch)
	funcs := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, isSecret := obj.(*corev1.Secret); isSecret && key.Name == testCredSecret {
				gets++
				if rotate != nil {
					rotate(c)
				}
			}
			return nil
		},
	}
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).WithInterceptorFuncs(funcs).
		WithObjects(credSecret(testCredSecret, "uid-1", firstPassword)).Build()
	envs := []corev1.EnvVar{
		secretEnv("KEA_DB_USER", testCredSecret, testKeyUsername, false),
		secretEnv("KEA_DB_PASSWORD", testCredSecret, testKeyPassword, false),
	}
	before, err := readCredentials(ctx, c, testNamespaceDefault, envs)
	if err != nil {
		t.Fatal(err)
	}

	// The Secret is rotated right after the operator read it.
	gets = 0
	rotate = func(c client.WithWatch) {
		rotate = nil
		s := &corev1.Secret{}
		if err := c.Get(ctx, types.NamespacedName{Name: testCredSecret, Namespace: testNamespaceDefault}, s); err != nil {
			t.Fatal(err)
		}
		s.Data[testKeyPassword] = []byte(secondPassword)
		if err := c.Update(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	during, err := readCredentials(ctx, c, testNamespaceDefault, envs)
	if err != nil {
		t.Fatal(err)
	}
	if gets != 1 {
		t.Errorf("the Secret was read %d times for one snapshot, want 1", gets)
	}
	if during.revision != before.revision || during.values["$KEA_DB_PASSWORD"] != firstPassword || during.values["$KEA_DB_USER"] != testKeaName {
		t.Errorf("snapshot mixes two states of the Secret: revision changed %v, values %v",
			during.revision != before.revision, len(during.values))
	}
	after, err := readCredentials(ctx, c, testNamespaceDefault, envs)
	if err != nil {
		t.Fatal(err)
	}
	if after.revision == before.revision || after.values["$KEA_DB_PASSWORD"] != secondPassword {
		t.Error("the next snapshot does not carry the rotated Secret under a new revision")
	}
	if none, err := readCredentials(ctx, c, testNamespaceDefault, nil); err != nil || none.revision != "" || none.values != nil {
		t.Errorf("no references: %+v, %v", none, err)
	}
}

// Cleanup decides by reference. When the pods cannot be listed, nothing is
// known about what they mount, and nothing is removed.
func TestConfigCleanupNeedsThePodList(t *testing.T) {
	var deleted []string
	funcs := countingDeletes(&deleted)
	failPods := false
	funcs.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, pods := list.(*corev1.PodList); pods && failPods {
			return fmt.Errorf("pods are unavailable")
		}
		return c.List(ctx, list, opts...)
	}
	r, c := newDhcp4Reconciler(t, &funcs, standaloneDhcp4Server())
	if err := reconcileDhcp4(r); err != nil {
		t.Fatal(err)
	}
	finishRollouts(t, c)
	failPods = true
	for _, life := range []int32{7200, 9000, 10800} {
		changeValidLifetime(t, c, life)
		if err := reconcileDhcp4(r); err != nil {
			t.Fatal(err)
		}
	}
	if len(deleted) != 0 {
		t.Fatalf("configuration objects %v were removed without knowing what the pods mount", deleted)
	}
	failPods = false
	if err := reconcileDhcp4(r); err != nil {
		t.Fatal(err)
	}
	// Current and previous revision stay; the two before them go.
	if len(deleted) != 2 {
		t.Errorf("removed %v once the pods could be listed, want the 2 revisions nothing references", deleted)
	}
}

// The DHCPv6 server gets the same treatment: a held rotation leaves the
// mounted Secret alone, and approval moves the pods to the staged one.
func dhcp6CredentialHoldServer(t *testing.T) (*KeaDhcp6ServerReconciler, client.Client, *keav1alpha1.KeaDhcp6Server) {
	t.Helper()
	persist := true
	server := &keav1alpha1.KeaDhcp6Server{
		ObjectMeta: metav1.ObjectMeta{Name: testDhcp4CR, Namespace: testNamespaceDefault, UID: "uid-v6"},
		Spec: keav1alpha1.KeaDhcp6ServerSpec{
			InterfacesConfig: keav1alpha1.InterfacesConfig{Interfaces: []string{testIfaceEth0}},
			LeaseDatabase:    &keav1alpha1.DatabaseConfig{Type: keav1alpha1.DatabaseTypeMemfile, Persist: &persist},
			HostsDatabase: &keav1alpha1.DatabaseConfig{Type: keav1alpha1.DatabaseTypeMySQL, Name: testHostsDBName, Host: testDBHost,
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: testCredSecret}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(controllerTestScheme(t)).WithStatusSubresource(&keav1alpha1.KeaDhcp6Server{}).
		WithObjects(server, credSecret(testCredSecret, "uid-1", firstPassword)).Build()
	return &KeaDhcp6ServerReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100)}, c, server
}

func TestDhcp6HeldCredentialRotationKeepsMountedSecret(t *testing.T) {
	ctx := context.Background()
	r, c, server := dhcp6CredentialHoldServer(t)
	mounted := func() (string, string) {
		t.Helper()
		if err := reconcileWith(r, testDhcp4CR); err != nil {
			t.Fatal(err)
		}
		name := mountedConfigSecret(t, c, testDhcp4CR, resources.ComponentDhcp6)
		s := &corev1.Secret{}
		if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespaceDefault}, s); err != nil {
			t.Fatalf("mounted configuration Secret %q: %v", name, err)
		}
		return name, string(s.Data[resources.ConfigFileName(resources.ComponentDhcp6)])
	}
	first, cfg := mounted()
	if !strings.Contains(cfg, firstPassword) {
		t.Fatal("the mounted Secret lacks the credentials")
	}
	rotateSecret(t, c, secondPassword)
	held, cfg := mounted()
	if held != first || !strings.Contains(cfg, firstPassword) {
		t.Fatalf("a held rotation reached the mounted Secret (%s -> %s)", first, held)
	}
	got := &keav1alpha1.KeaDhcp6Server{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(server), got); err != nil {
		t.Fatal(err)
	}
	cond := findCondition(got.Status.Conditions, keav1alpha1.ConditionTypeCredentialsRolloutPending)
	marker := resources.ApproveCredentialRolloutAnnotation + "="
	if cond == nil || cond.Status != condTrue {
		t.Fatalf("CredentialsRolloutPending = %+v, want True", cond)
	}
	got.Annotations = map[string]string{
		resources.ApproveCredentialRolloutAnnotation: strings.Fields(cond.Message[strings.Index(cond.Message, marker)+len(marker):])[0]}
	if err := c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	rolled, cfg := mounted()
	if rolled == first || !strings.Contains(cfg, secondPassword) {
		t.Fatalf("approval did not move the pods to the Secret of the rotated credentials (%s)", rolled)
	}
	finishRollouts(t, c)
	if err := reconcileWith(r, testDhcp4CR); err != nil {
		t.Fatal(err)
	}
	if exists(t, c, &corev1.Secret{}, first) {
		t.Error("the Secret of the previous credentials was not removed after its last user went away")
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(server), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.ConfigMapRef == resources.ConfigMapName(testDhcp4CR, resources.ComponentDhcp6) || !exists(t, c, &corev1.ConfigMap{}, got.Status.ConfigMapRef) {
		t.Errorf("status.configMapRef %q does not name the rendered ConfigMap", got.Status.ConfigMapRef)
	}
}

// heldConfigMissing returns the pending condition condType when it reports
// that the held pods mount configuration that no longer exists.
func heldConfigMissing(conditions []keav1alpha1.ConditionStatus, condType, object string) bool {
	cond := findCondition(conditions, condType)
	return cond != nil && cond.Status == condTrue && cond.Reason == reasonHeldConfigMissing && strings.Contains(cond.Message, object)
}

// The operator cannot write again what held pods mount: the Secret of
// credentials it no longer has, or the objects of an earlier release. When
// one of them is deleted the running pods are left alone, the pending
// condition says that they cannot be replaced, and approving the restart
// moves them to objects that exist.
func TestMissingHeldSecretIsReported(t *testing.T) {
	for _, ha := range []bool{false, true} {
		name := subtestStandalone
		if ha {
			name = "ha"
		}
		t.Run(name, func(t *testing.T) {
			var deleted []string
			r, c := credentialHoldServer(t, ha, &deleted)
			rotateSecret(t, c, secondPassword)
			if err := reconcileDhcp4(r); err != nil {
				t.Fatal(err)
			}
			pending := pendingCredentials(t, c)
			if cond := conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeCredentialsRolloutPending); cond.Reason == reasonHeldConfigMissing {
				t.Fatalf("a hold whose Secrets exist reports %+v", cond)
			}
			_, _, tmpl := workloadState(t, c, ha)
			_, mounted := configVolumeSources(&tmpl)
			removeSecret(t, c, mounted[0])
			drainWarnings(r.Recorder.(*record.FakeRecorder))
			for range 3 {
				if err := reconcileDhcp4(r); err != nil {
					t.Fatal(err)
				}
			}
			var announced []string
			for _, e := range drainWarnings(r.Recorder.(*record.FakeRecorder)) {
				if strings.Contains(e, reasonHeldConfigMissing) {
					announced = append(announced, e)
				}
			}
			if len(announced) != 1 || !strings.Contains(announced[0], mounted[0]) {
				t.Errorf("warning events over three reconciles = %q, want one naming %s", announced, mounted[0])
			}
			if !heldConfigMissing(getDhcp4(t, c).Status.Conditions, keav1alpha1.ConditionTypeCredentialsRolloutPending, "Secret "+mounted[0]) {
				t.Errorf("CredentialsRolloutPending = %+v, want it to report the missing Secret %s",
					conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeCredentialsRolloutPending), mounted[0])
			}
			if pendingCredentials(t, c) != pending {
				t.Error("the report lost the approval annotation of the pending revision")
			}
			if _, _, after := workloadState(t, c, ha); !reflect.DeepEqual(tmpl, after) {
				t.Fatal("a missing Secret restarted the held pods without approval")
			}

			updateDhcp4Spec(t, c, func(s *keav1alpha1.KeaDhcp4Server) {
				s.Annotations = map[string]string{resources.ApproveCredentialRolloutAnnotation: pending}
			})
			if err := reconcileDhcp4(r); err != nil {
				t.Fatal(err)
			}
			_, _, rolled := workloadState(t, c, ha)
			_, nowMounted := configVolumeSources(&rolled)
			if len(nowMounted) != len(mounted) || !secretsHold(t, c, nowMounted, secondPassword) {
				t.Errorf("after approval the pods mount %v, want Secrets that exist with the second credentials", nowMounted)
			}
			if cond := conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeCredentialsRolloutPending); cond == nil || cond.Status != condFalse {
				t.Errorf("CredentialsRolloutPending = %+v, want False after the approved rollout", cond)
			}
		})
	}
}

// The same for the fixed-name Secret of an earlier release whose template is
// held: it is not written again, and the hold reports it.
func TestMissingLegacySecretIsReported(t *testing.T) {
	t.Run(subtestStandalone, func(t *testing.T) {
		var deleted []string
		r, c := credentialHoldServer(t, false, &deleted)
		legacyTmpl := asRevision5(t, c)
		legacySecret := resources.ConfigSecretName(testDhcp4CR, testComponent4)
		if err := reconcileDhcp4(r); err != nil {
			t.Fatal(err)
		}
		if cond := conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeRestartPending); cond == nil || cond.Status != condTrue || cond.Reason == reasonHeldConfigMissing {
			t.Fatalf("RestartPending = %+v, want a plain hold", cond)
		}
		removeSecret(t, c, legacySecret)
		if err := reconcileDhcp4(r); err != nil {
			t.Fatal(err)
		}
		if !heldConfigMissing(getDhcp4(t, c).Status.Conditions, keav1alpha1.ConditionTypeRestartPending, "Secret "+legacySecret) {
			t.Errorf("RestartPending = %+v, want it to report the missing Secret %s",
				conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeRestartPending), legacySecret)
		}
		if exists(t, c, &corev1.Secret{}, legacySecret) {
			t.Error("the operator wrote the fixed-name Secret of the earlier release again")
		}
		if _, _, tmpl := workloadState(t, c, false); !reflect.DeepEqual(tmpl, legacyTmpl) {
			t.Fatal("a missing Secret restarted the held pods without approval")
		}
	})
}

func TestDhcp6MissingHeldSecretIsReported(t *testing.T) {
	ctx := context.Background()
	t.Run(subtestStandalone, func(t *testing.T) {
		r, c, server := dhcp6CredentialHoldServer(t)
		if err := reconcileWith(r, testDhcp4CR); err != nil {
			t.Fatal(err)
		}
		held := mountedConfigSecret(t, c, testDhcp4CR, resources.ComponentDhcp6)
		rotateSecret(t, c, secondPassword)
		if err := reconcileWith(r, testDhcp4CR); err != nil {
			t.Fatal(err)
		}
		removeSecret(t, c, held)
		if err := reconcileWith(r, testDhcp4CR); err != nil {
			t.Fatal(err)
		}
		got := &keav1alpha1.KeaDhcp6Server{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(server), got); err != nil {
			t.Fatal(err)
		}
		if !heldConfigMissing(got.Status.Conditions, keav1alpha1.ConditionTypeCredentialsRolloutPending, "Secret "+held) {
			t.Errorf("CredentialsRolloutPending = %+v, want it to report the missing Secret %s",
				findCondition(got.Status.Conditions, keav1alpha1.ConditionTypeCredentialsRolloutPending), held)
		}
		if now := mountedConfigSecret(t, c, testDhcp4CR, resources.ComponentDhcp6); now != held {
			t.Fatalf("a missing Secret moved the held pods to %s without approval", now)
		}
	})
}

// removeSecret deletes a Secret that must exist.
func removeSecret(t *testing.T, c client.Client, name string) {
	t.Helper()
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespaceDefault}}
	if err := c.Delete(context.Background(), s); err != nil {
		t.Fatal(err)
	}
}

// setRollouts stands in for the workload controllers, which no test runs: it
// reports every Deployment and StatefulSet as rolled out (all pods of the
// current template, and available) or as in the middle of a rollout that
// still has a pod of the revision being replaced.
func setRollouts(t *testing.T, c client.Client, done bool) {
	t.Helper()
	ctx := context.Background()
	deployments := &appsv1.DeploymentList{}
	if err := c.List(ctx, deployments); err != nil {
		t.Fatal(err)
	}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
		if !done {
			d.Status.Replicas = 2
		}
		if err := c.Status().Update(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	sets := &appsv1.StatefulSetList{}
	if err := c.List(ctx, sets); err != nil {
		t.Fatal(err)
	}
	for i := range sets.Items {
		s := &sets.Items[i]
		const updateRevision = "revision-b"
		s.Status = appsv1.StatefulSetStatus{ObservedGeneration: s.Generation, CurrentRevision: updateRevision, UpdateRevision: updateRevision}
		if !done {
			s.Status.CurrentRevision = "revision-a"
		}
		if err := c.Status().Update(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
}

func finishRollouts(t *testing.T, c client.Client) {
	t.Helper()
	setRollouts(t, c, true)
}

// While a rollout is in progress the workload controller can still create a
// pod from the revision being replaced, whether or not one exists at the
// moment, so nothing is removed, however long the rollout takes. Once it has
// finished, the previous configuration revision stays, and the Secrets of
// the credentials that were rotated out go.
func TestCleanupWaitsForTheRollout(t *testing.T) {
	for _, ha := range []bool{false, true} {
		name := subtestStandalone
		if ha {
			name = "ha"
		}
		t.Run(name, func(t *testing.T) {
			var deleted []string
			r, c := credentialHoldServer(t, ha, &deleted)
			finishRollouts(t, c)
			first := configObjectPrints(t, c)

			// A configuration change, which also rolls out a rotation, and
			// then two more changes while the first rollout is stuck. No pod
			// mounts anything in this test.
			rotateSecret(t, c, secondPassword)
			setRollouts(t, c, false) // the fake client does not advance metadata.generation
			for _, life := range []int32{7200, 9000, 10800} {
				changeValidLifetime(t, c, life)
				for range 2 {
					if err := reconcileDhcp4(r); err != nil {
						t.Fatal(err)
					}
				}
			}
			if len(deleted) != 0 {
				t.Fatalf("%v removed while a rollout was in progress", deleted)
			}
			stuck := configObjectPrints(t, c)
			for obj := range first {
				if _, ok := stuck[obj]; !ok {
					t.Errorf("%s, which the revision being replaced mounts, is gone", obj)
				}
			}

			finishRollouts(t, c)
			if err := reconcileDhcp4(r); err != nil {
				t.Fatal(err)
			}
			_, meta, tmpl := workloadState(t, c, ha)
			current, previous := meta[resources.ConfigRevisionAnnotation], meta[resources.PreviousConfigRevisionAnnotation]
			if current == "" || previous == "" || current == previous {
				t.Fatalf("recorded configuration revisions: current %q previous %q", current, previous)
			}
			cms, mounted := configVolumeSources(&tmpl)
			after := configObjectPrints(t, c)
			for _, cm := range cms {
				if _, ok := after["cm/"+cm]; !ok {
					t.Errorf("ConfigMap %s, which the pod template mounts, was removed", cm)
				}
			}
			if !secretsHold(t, c, mounted, secondPassword) {
				t.Errorf("the Secrets the pod template mounts (%v) do not hold the current credentials", mounted)
			}
			keptPrevious := false
			for obj := range after {
				name := obj[strings.Index(obj, "/")+1:]
				switch {
				case strings.HasPrefix(obj, "cm/") && strings.HasSuffix(name, "-"+previous):
					keptPrevious = true
				case strings.HasPrefix(obj, "cm/") && !strings.HasSuffix(name, "-"+current):
					t.Errorf("ConfigMap %s is neither of the current nor of the previous revision", name)
				case strings.HasPrefix(obj, "secret/") && name != testCredSecret && secretsHold(t, c, []string{name}, firstPassword):
					t.Errorf("Secret %s still holds the credentials that were rotated out", name)
				}
			}
			if !keptPrevious {
				t.Errorf("the previous configuration revision %s was not kept: %v", previous, after)
			}
		})
	}
}

func TestRolloutSettled(t *testing.T) {
	one := int32(1)
	deploy := func(gen, observed int64, replicas, updated, available int32) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Generation: gen}, Spec: appsv1.DeploymentSpec{Replicas: &one},
			Status: appsv1.DeploymentStatus{ObservedGeneration: observed, Replicas: replicas, UpdatedReplicas: updated, AvailableReplicas: available}}
	}
	sts := func(gen, observed int64, current, update string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Generation: gen},
			Status: appsv1.StatefulSetStatus{ObservedGeneration: observed, CurrentRevision: current, UpdateRevision: update}}
	}
	for name, tc := range map[string]struct {
		workload client.Object
		want     bool
	}{
		"deployment rolled out":                        {deploy(3, 3, 1, 1, 1), true},
		"deployment just created":                      {deploy(1, 0, 0, 0, 0), false},
		"deployment template not observed yet":         {deploy(4, 3, 1, 1, 1), false},
		"deployment old pod still serving":             {deploy(3, 3, 2, 1, 1), false},
		"deployment old pod gone, new one not ready":   {deploy(3, 3, 1, 1, 0), false},
		"deployment recreate, new pod not created yet": {deploy(3, 3, 0, 0, 0), false},
		"statefulset rolled out":                       {sts(2, 2, "b", "b"), true},
		"statefulset just created":                     {sts(1, 0, "", ""), false},
		"statefulset template not observed yet":        {sts(3, 2, "b", "b"), false},
		"statefulset rolling":                          {sts(2, 2, "a", "b"), false},
		"no workload":                                  {nil, false},
	} {
		if got := rolloutSettled(tc.workload); got != tc.want {
			t.Errorf("%s: settled = %v, want %v", name, got, tc.want)
		}
	}
}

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
	"net"
	"net/url"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/harollout"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// KeaDhcp4ServerReconciler reconciles a KeaDhcp4Server object.
type KeaDhcp4ServerReconciler struct {
	client.Client
	// APIReader reads without the manager's cache, which only holds Stork
	// agent pods. Nil falls back to the client.
	APIReader   client.Reader
	Scheme      *runtime.Scheme
	Recorder    record.EventRecorder
	IsOpenShift bool
	// Exec runs status-get in the Kea pods for their status; nil skips it,
	// and with it the stepping of HA rolling updates, which rests on it.
	Exec PodExecutor
	// waits tracks rollouts that wait; see reportHARollout.
	waits rolloutWaits
}

// +kubebuilder:rbac:groups=kea.openshift.io,resources=keadhcp4servers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kea.openshift.io,resources=keadhcp4servers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kea.openshift.io,resources=keadhcp4servers/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=podmonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=route.openshift.io,resources=routes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kea.openshift.io,resources=keastorkservers,verbs=get;list;watch

// Reconcile reconciles the KeaDhcp4Server custom resource.
func (r *KeaDhcp4ServerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// 1. Fetch the CR.
	server := &keav1alpha1.KeaDhcp4Server{}
	if err := r.Get(ctx, req.NamespacedName, server); err != nil {
		if errors.IsNotFound(err) {
			logger.Info("KeaDhcp4Server resource not found, ignoring")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !server.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	logger.Info("reconciling KeaDhcp4Server", "name", server.Name)

	component := "dhcp4"
	labels := resources.CommonLabels(server.Name, component)
	haEnabled := server.Spec.HighAvailability != nil

	replicas := server.Spec.Replicas
	if replicas == nil {
		one := int32(1)
		replicas = &one
	}

	// 2. Auto-fill empty HA peer URLs from the StatefulSet naming convention.
	if haEnabled {
		haPort, _ := kea.HAListenerPort(server.Spec.HighAvailability, server.Spec.ControlSocket)
		fillPeerURLs(server.Spec.HighAvailability, server.Namespace, server.Name, component, haPort)
	}

	// 3. Build env var references for database credentials.
	// Instead of resolving secrets and embedding them in the ConfigMap,
	// we use env var placeholders in the config and SecretKeyRef env vars
	// on the container. The placeholders are expanded at startup.
	renderer := kea.NewDhcp4ConfigRenderer(&server.Spec)
	secretEnvVars := dhcp4CredentialEnv(server, renderer)

	// Read the referenced credential Secrets: their values, and the revision
	// of the same read. The revision goes on the pod template and into the
	// name of the configuration Secret, so rotating a credential rolls the
	// pods onto a new Secret.
	creds, done, err := credentialsGate(ctx, r.Client, r.Recorder, server, &server.Status.Conditions, &server.Status.Phase, secretEnvVars)
	if done {
		return ctrl.Result{}, err
	}

	// 4. Render and validate the whole configuration. Nothing is written yet.
	plan, configJSON, storage, err := renderDhcp4(renderer, server, *replicas, haEnabled)
	if err != nil {
		return r.failDhcp4Render(ctx, server, err)
	}

	// Refuse to switch between standalone and HA in place: the new workload
	// kind would start next to the old one and both would serve the pool.
	// It runs after the credentials and the rendering above, so
	// ModeChangeRequiresMigration is only reported for a target that passed
	// both, and before the first write, so the serving workload is untouched.
	reason, conflict, err := r.dhcp4WorkloadConflict(ctx, server, component, haEnabled, storage)
	if err != nil {
		return ctrl.Result{}, err
	}
	if conflict != "" {
		return r.blockDhcp4ModeChange(ctx, server, reason, conflict)
	}

	// Write the configuration under the names of its revision. No object a
	// running pod reads is modified, and a failed write stops the reconcile
	// before the workload template can point at the new revision.
	configHash, err := r.writeDhcp4Configs(ctx, server, component, labels, plan, configJSON, creds)
	if err != nil {
		return r.failDhcp4Apply(ctx, server, err)
	}

	setCondition(&server.Status.Conditions, keav1alpha1.ConditionTypeConfigValid, "True", "ConfigRendered", "Configuration rendered successfully")

	// 4. Reconcile ServiceAccount.
	sa := resources.BuildServiceAccount(server.Namespace, server.Name, labels)
	if err := reconcileResource(ctx, r.Client, r.Scheme, server, sa); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconciling ServiceAccount: %w", err)
	}

	// Auto-bind the kea-dhcp SCC to the service account in the default namespace.
	if r.IsOpenShift && server.Namespace == DefaultNamespace {
		if err := ensureSCCRoleBinding(ctx, r.Client, server.Namespace, server.Name); err != nil {
			logger.Error(err, "failed to ensure SCC RoleBinding")
		}
	}

	// 5. Extract common pod parameters.
	pp := r.resolveDhcp4PodParams(server)
	// Decide what may restart the pods: a credentials rollout, and a pod
	// template rendered by an earlier operator release, are both held back
	// while the pods keep memfile leases in pod-local storage.
	durable := leasesDurable(server.Spec.LeaseDatabase, storage)
	reportLeasesDurable(&server.Status.Conditions, server.Spec.LeaseDatabase, storage)
	pp.leaseClaimName, pp.leaseClaim = storage.claimName, storage.claim
	existing, err := getWorkload(ctx, r.Client,
		types.NamespacedName{Name: resources.DeploymentName(server.Name, component), Namespace: server.Namespace}, haEnabled)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The configuration as earlier template revisions rendered it, so that
	// the probe control socket alone does not restart held pods.
	hashes := configHashes{current: configHash}
	if existing != nil && !durable {
		hashes.preProbe = dhcp4PreProbeHash(renderer, server, *replicas, haEnabled)
	}
	rollout := decideCredentialRollout(existing, creds.revision, hashes, durable,
		server.Annotations[resources.ApproveCredentialRolloutAnnotation])
	pp.templateHold = decideTemplateHold(existing, server, server.Status.ObservedGeneration, durable, hashes, rollout.stamp)
	rollout = settleCredentialHold(rollout, pp.templateHold, existing, dhcp4ConfigSecrets(server, component, configHash, rollout.applied, *replicas, haEnabled))
	pp.podAnnotations = withCredentialsRevision(pp.podAnnotations, rollout.stamp)
	pp.appliedCredentials = rollout.applied
	pp.keptRevisions = keptConfigRevisions(configHash, rollout, creds, pp.templateHold)
	pp.existing = existing
	if plan != nil {
		pp.haConfigs = plan.configs
	}
	missing, err := missingHeldConfig(ctx, r.reader(), existing, server.Name, component, rollout, pp.templateHold)
	if err != nil {
		return ctrl.Result{}, err
	}
	reportHolds(&server.Status.Conditions, r.Recorder, server, rollout, pp.templateHold, missing)

	// Resolve Stork agent sidecar params (if enabled).
	storkAgent, err := r.resolveDhcp4StorkAgent(ctx, server)
	if err != nil {
		return ctrl.Result{}, err
	}

	// 6. Reconcile workload (StatefulSet for HA, Deployment otherwise).
	readyReplicas, rollout4, err := r.reconcileDhcp4Workload(ctx, server, component, pp, replicas, configHash, storkAgent, haEnabled, durable)
	if err != nil {
		return ctrl.Result{}, err
	}
	waiting := rollout4.stepped && rollout4.plan.Phase == harollout.Waiting
	stepRecheck := reportHARollout(&server.Status.Conditions, r.Recorder, server, rollout4,
		r.waits.overdue(client.ObjectKeyFromObject(server), waiting))

	// 7. Reconcile Service if control socket is HTTP.
	if err := r.reconcileDhcp4ControlService(ctx, server, component); err != nil {
		return ctrl.Result{}, err
	}

	// 8. Reconcile PodMonitor and Stork metrics Service (when stork is enabled).
	if err := r.reconcileDhcp4StorkMonitoring(ctx, server, component, storkAgent); err != nil {
		return ctrl.Result{}, err
	}

	// 9. Update status.
	recheck, err := r.updateDhcp4Status(ctx, server, component, configHash, readyReplicas, replicas, haEnabled,
		heldChanges{credentials: rollout.pending, unverified: pp.templateHold.unverified != ""})
	if err != nil {
		return ctrl.Result{}, err
	}

	r.Recorder.Event(server, corev1.EventTypeNormal, "Reconciled", "Successfully reconciled KeaDhcp4Server")

	if stepRecheck > 0 && (recheck == 0 || stepRecheck < recheck) {
		recheck = stepRecheck
	}
	return ctrl.Result{RequeueAfter: recheck}, nil
}

// dhcp4PodParams holds resolved pod-level parameters shared between the HA
// StatefulSet and standard Deployment workload builders.
type dhcp4PodParams struct {
	image          string
	hostNetwork    bool
	nodeSelector   map[string]string
	tolerations    []corev1.Toleration
	affinity       *corev1.Affinity
	podAnnotations map[string]string
	tlsSecretName  string
	// appliedCredentials is recorded on the workload object.
	appliedCredentials string
	// templateHold keeps an earlier release's pod template; see decideTemplateHold.
	templateHold templateHold
	// existing is the current workload, or nil.
	existing client.Object
	// leaseClaimName (standalone) and leaseClaim (HA) put the lease file on
	// a persistent volume; see planLeaseStorage.
	leaseClaimName string
	leaseClaim     *resources.LeaseClaimParams
	// haConfigs are the configurations rendered for the HA ordinals.
	haConfigs [][]byte
	// keptRevisions are the configuration and credentials revisions whose
	// objects stay staged; see collectStaleConfigs.
	keptRevisions keptRevisions
}

// resolveDhcp4PodParams extracts common pod parameters from the CR spec.
func (r *KeaDhcp4ServerReconciler) resolveDhcp4PodParams(server *keav1alpha1.KeaDhcp4Server) dhcp4PodParams {
	pp := dhcp4PodParams{
		image: server.Spec.Container.Image,
	}
	if server.Spec.HostNetwork != nil {
		pp.hostNetwork = *server.Spec.HostNetwork
	}
	if server.Spec.Placement != nil {
		pp.nodeSelector = server.Spec.Placement.NodeSelector
		pp.tolerations = server.Spec.Placement.Tolerations
		pp.affinity = server.Spec.Placement.Affinity
		pp.podAnnotations = server.Spec.Placement.PodAnnotations
	}
	if server.Spec.HighAvailability != nil && server.Spec.HighAvailability.TLS != nil {
		pp.tlsSecretName = server.Spec.HighAvailability.TLS.SecretRef.Name
	}
	return pp
}

// resolveDhcp4StorkAgent resolves the Stork agent sidecar params (if enabled),
// auto-discovering the Stork server when no explicit serverURL is configured.
func (r *KeaDhcp4ServerReconciler) resolveDhcp4StorkAgent(ctx context.Context, server *keav1alpha1.KeaDhcp4Server) (*resources.StorkSidecarParams, error) {
	if server.Spec.Stork == nil || !server.Spec.Stork.Enabled {
		return nil, nil
	}
	logger := log.FromContext(ctx)
	storkCfg := server.Spec.Stork.DeepCopy()

	// Auto-discover Stork server if no explicit serverURL is set.
	var discovered *StorkServerInfo
	if storkCfg.ServerURL == "" {
		if info := resolveStorkServer(ctx, r.Client, server.Namespace, storkCfg.StorkServerRef); info != nil {
			discovered = info
			storkCfg.ServerURL = info.ServerURL
			storkCfg.ServerTokenSecretRef = &corev1.LocalObjectReference{Name: info.TokenSecretName}
			logger.Info("auto-discovered Stork server for agent registration", "serverURL", info.ServerURL)
		}
	}

	var serverToken string
	if storkCfg.ServerTokenSecretRef != nil {
		serverToken, _ = resolveSecretValue(ctx, r.Client, server.Namespace, storkCfg.ServerTokenSecretRef, secretKeyToken)
	}
	storkAgent, err := resources.ResolveStorkParams(storkCfg, serverToken)
	if err != nil {
		return nil, fmt.Errorf("resolving stork agent params: %w", err)
	}
	if storkAgent != nil && discovered != nil {
		storkAgent.ServerName = discovered.Name
	}
	return storkAgent, nil
}

// reconcileDhcp4Workload reconciles the StatefulSet (HA) or Deployment (standard)
// workload and returns the number of ready replicas and, for an HA pair
// whose rolling updates the operator steps, where its rollout stands.
func (r *KeaDhcp4ServerReconciler) reconcileDhcp4Workload(
	ctx context.Context,
	server *keav1alpha1.KeaDhcp4Server,
	component string,
	pp dhcp4PodParams,
	replicas *int32,
	configHash string,
	storkAgent *resources.StorkSidecarParams,
	haEnabled bool,
	durable bool,
) (int32, haRollout, error) {
	if haEnabled {
		return r.reconcileDhcp4HAWorkload(ctx, server, component, pp, replicas, configHash, storkAgent, durable)
	}
	ready, err := r.reconcileDhcp4Deployment(ctx, server, component, pp, replicas, configHash, storkAgent)
	return ready, haRollout{}, err
}

// reconcileDhcp4HAWorkload reconciles the headless Service, per-pod Services and
// StatefulSet for HA mode, returning the ready replica count.
func (r *KeaDhcp4ServerReconciler) reconcileDhcp4HAWorkload(
	ctx context.Context,
	server *keav1alpha1.KeaDhcp4Server,
	component string,
	pp dhcp4PodParams,
	replicas *int32,
	configHash string,
	storkAgent *resources.StorkSidecarParams,
	durable bool,
) (int32, haRollout, error) {
	var readyReplicas int32
	var rollout haRollout

	// HA mode: create headless Service + StatefulSet.
	haPort, _ := kea.HAListenerPort(server.Spec.HighAvailability, server.Spec.ControlSocket)

	// Headless Service for StatefulSet DNS.
	hlSvc := resources.BuildHeadlessService(resources.ServiceParams{
		Namespace: server.Namespace,
		CRName:    server.Name,
		Component: component,
		Port:      haPort,
		Protocol:  corev1.ProtocolTCP,
	})
	if err := reconcileResource(ctx, r.Client, r.Scheme, server, hlSvc); err != nil {
		return readyReplicas, rollout, fmt.Errorf("reconciling headless Service: %w", err)
	}

	// Per-ordinal configuration objects of this revision (see applyHAConfigs).
	// The Secrets are those of the credentials revision the pods run.
	rev := resources.ShortRevision(configHash)
	cmNames := make(map[int]string, int(*replicas))
	for i := int32(0); i < *replicas; i++ {
		cmNames[int(i)] = resources.HAConfigMapRevisionName(server.Name, component, int(i), rev)
	}
	secretNames := haConfigSecrets(server.Name, component, configHash, pp.appliedCredentials, *replicas)

	// Create per-pod Services with stable ClusterIPs for HA peer communication.
	// The headless Service resolves to ephemeral pod IPs, but per-pod Services
	// have stable ClusterIPs that survive pod restarts.
	svcParams := resources.ServiceParams{
		Namespace: server.Namespace,
		CRName:    server.Name,
		Component: component,
		Port:      haPort,
		Protocol:  corev1.ProtocolTCP,
	}
	for i := int32(0); i < *replicas; i++ {
		perPodSvc := resources.BuildPerPodService(svcParams, int(i))
		if err := reconcileResource(ctx, r.Client, r.Scheme, server, perPodSvc); err != nil {
			return readyReplicas, rollout, fmt.Errorf("reconciling per-pod Service for ordinal %d: %w", i, err)
		}
	}

	// Build a mapping from headless hostnames (in the config) to per-pod Service
	// hostnames (with stable ClusterIPs). The init container resolves the Service
	// DNS and replaces the headless hostname in the config.
	peerHostnameMap := make(map[string]string)
	for i, peer := range server.Spec.HighAvailability.Peers {
		u, err := url.Parse(peer.URL)
		if err != nil {
			continue
		}
		headlessHostname := u.Hostname()
		if err := resources.ValidateHostname(headlessHostname); err != nil {
			return readyReplicas, rollout, fmt.Errorf("HA peer %d URL: %w", i, err)
		}
		perPodSvcName := resources.PerPodServiceName(server.Name, component, i)
		perPodSvcHostname := fmt.Sprintf("%s.%s.svc.cluster.local", perPodSvcName, server.Namespace)
		peerHostnameMap[headlessHostname] = perPodSvcHostname
	}

	// Build peer address map from HA peer specs.
	peerAddresses := make(map[int]string)
	for i, peer := range server.Spec.HighAvailability.Peers {
		if peer.Address != "" {
			peerAddresses[i] = peer.Address
		}
	}

	sp := resources.StatefulSetParams{
		Namespace:          server.Namespace,
		CRName:             server.Name,
		Component:          component,
		Command:            resources.DefaultCommandForComponent(component),
		ConfigFileName:     resources.ConfigFileName(component),
		Image:              pp.image,
		ImagePullPolicy:    server.Spec.Container.ImagePullPolicy,
		Replicas:           replicas,
		Resources:          server.Spec.Container.Resources,
		HostNetwork:        pp.hostNetwork,
		NodeSelector:       pp.nodeSelector,
		Tolerations:        pp.tolerations,
		Affinity:           pp.affinity,
		TLSSecretName:      pp.tlsSecretName,
		ServiceAccountName: resources.ServiceAccountName(server.Name),
		ConfigHash:         configHash,
		ImagePullSecrets:   server.Spec.Container.ImagePullSecrets,
		PodAnnotations:     pp.podAnnotations,
		ConfigMapNames:     cmNames,
		PeerHostnameMap:    peerHostnameMap,
		NADInterface:       nadInterface(server),
		NADSubnet:          nadSubnet(server),
		PeerAddresses:      peerAddresses,
		StorkAgent:         storkAgent,
		ConfigSecretNames:  secretNames,
		LeaseClaim:         pp.leaseClaim,
		HAPeerSettings:     haPeerSettings(server.Spec.HighAvailability),
	}
	sts := resources.BuildStatefulSet(sp)
	withAppliedCredentials(sts, pp.appliedCredentials)
	applyTemplateHold(sts, pp.templateHold)
	if pp.templateHold.keep == nil {
		recordConfigRevision(sts, pp.existing, rev)
	}
	// Last, on the pod template as it will be stored: how far a rolling
	// update of it may go.
	rollout, err := planHARollout(ctx, instanceCollector{reader: r.reader(), exec: r.Exec, now: time.Now}, server,
		server.Spec.HighAvailability, component, sts, pp.existing, durable, pp.haConfigs)
	if err != nil {
		return readyReplicas, rollout, fmt.Errorf("planning the rolling update: %w", err)
	}
	if err := reconcileResource(ctx, r.Client, r.Scheme, server, sts); err != nil {
		return readyReplicas, rollout, fmt.Errorf("reconciling StatefulSet: %w", err)
	}
	collectStaleConfigs(ctx, r.Client, r.reader(), server, component, sts, pp.keptRevisions)

	// Get ready replicas from StatefulSet.
	currentSTS := &appsv1.StatefulSet{}
	stsKey := types.NamespacedName{
		Name:      resources.StatefulSetName(server.Name, component),
		Namespace: server.Namespace,
	}
	if err := r.Get(ctx, stsKey, currentSTS); err == nil {
		readyReplicas = currentSTS.Status.ReadyReplicas
	}
	return readyReplicas, rollout, nil
}

// reconcileDhcp4Deployment reconciles the standard (non-HA) Deployment workload,
// returning the ready replica count.
func (r *KeaDhcp4ServerReconciler) reconcileDhcp4Deployment(
	ctx context.Context,
	server *keav1alpha1.KeaDhcp4Server,
	component string,
	pp dhcp4PodParams,
	replicas *int32,
	configHash string,
	storkAgent *resources.StorkSidecarParams,
) (int32, error) {
	var readyReplicas int32

	// Standard mode: Deployment.
	dp := resources.DeploymentParams{
		Namespace:          server.Namespace,
		CRName:             server.Name,
		Component:          component,
		Command:            resources.DefaultCommandForComponent(component),
		ConfigFileName:     resources.ConfigFileName(component),
		ConfigMapName:      resources.ConfigMapRevisionName(server.Name, component, resources.ShortRevision(configHash)),
		Image:              pp.image,
		ImagePullPolicy:    server.Spec.Container.ImagePullPolicy,
		Replicas:           replicas,
		Resources:          server.Spec.Container.Resources,
		HostNetwork:        pp.hostNetwork,
		NodeSelector:       pp.nodeSelector,
		Tolerations:        pp.tolerations,
		Affinity:           pp.affinity,
		TLSSecretName:      pp.tlsSecretName,
		ServiceAccountName: resources.ServiceAccountName(server.Name),
		ConfigHash:         configHash,
		ImagePullSecrets:   server.Spec.Container.ImagePullSecrets,
		PodAnnotations:     pp.podAnnotations,
		NADInterface:       nadInterface(server),
		NADSubnet:          nadSubnet(server),
		StorkAgent:         storkAgent,
		ConfigSecretName:   standaloneConfigSecret(server.Name, component, configHash, pp.appliedCredentials),
		LeaseClaimName:     pp.leaseClaimName,
	}
	deploy := resources.BuildDeployment(dp)
	withAppliedCredentials(deploy, pp.appliedCredentials)
	applyTemplateHold(deploy, pp.templateHold)
	if pp.templateHold.keep == nil {
		recordConfigRevision(deploy, pp.existing, resources.ShortRevision(configHash))
	}
	if err := reconcileResource(ctx, r.Client, r.Scheme, server, deploy); err != nil {
		return readyReplicas, fmt.Errorf("reconciling Deployment: %w", err)
	}
	collectStaleConfigs(ctx, r.Client, r.reader(), server, component, deploy, pp.keptRevisions)

	currentDeploy := &appsv1.Deployment{}
	deployKey := types.NamespacedName{
		Name:      resources.DeploymentName(server.Name, component),
		Namespace: server.Namespace,
	}
	if err := r.Get(ctx, deployKey, currentDeploy); err == nil {
		readyReplicas = currentDeploy.Status.ReadyReplicas
	}
	return readyReplicas, nil
}

// reconcileDhcp4ControlService reconciles the control-socket Service when the
// control socket uses HTTP.
func (r *KeaDhcp4ServerReconciler) reconcileDhcp4ControlService(ctx context.Context, server *keav1alpha1.KeaDhcp4Server, component string) error {
	if server.Spec.ControlSocket == nil || server.Spec.ControlSocket.SocketType != "http" {
		return nil
	}
	port := kea.DefaultHAListenerPort
	if server.Spec.ControlSocket.SocketPort != nil {
		port = *server.Spec.ControlSocket.SocketPort
	}
	svc := resources.BuildService(resources.ServiceParams{
		Namespace: server.Namespace,
		CRName:    server.Name,
		Component: component,
		Port:      port,
		Protocol:  corev1.ProtocolTCP,
	})
	if err := reconcileResource(ctx, r.Client, r.Scheme, server, svc); err != nil {
		return fmt.Errorf("reconciling Service: %w", err)
	}
	return nil
}

// reconcileDhcp4StorkMonitoring reconciles the PodMonitor, Stork metrics Service
// and (on OpenShift) the metrics Route when the Stork agent is enabled, and
// deletes them when it is disabled.
func (r *KeaDhcp4ServerReconciler) reconcileDhcp4StorkMonitoring(ctx context.Context, server *keav1alpha1.KeaDhcp4Server, component string, storkAgent *resources.StorkSidecarParams) error {
	if storkAgent == nil {
		return deleteStorkMonitoring(ctx, r.Client, server, component, r.IsOpenShift)
	}
	logger := log.FromContext(ctx)

	pm := resources.BuildPodMonitor(server.Namespace, server.Name, component)
	if err := reconcileResource(ctx, r.Client, r.Scheme, server, pm); err != nil {
		logger.Error(err, "failed to reconcile PodMonitor (monitoring.coreos.com CRD may not be installed)")
	}

	storkSvc := resources.BuildStorkMetricsService(resources.StorkMetricsServiceParams{
		Namespace:      server.Namespace,
		CRName:         server.Name,
		Component:      component,
		AgentPort:      storkAgent.Port,
		PrometheusPort: storkAgent.PrometheusPort,
	})
	if err := reconcileResource(ctx, r.Client, r.Scheme, server, storkSvc); err != nil {
		return fmt.Errorf("reconciling Stork metrics Service: %w", err)
	}

	// On OpenShift, create a Route for the Stork Prometheus metrics endpoint.
	if r.IsOpenShift {
		route := resources.BuildStorkMetricsRoute(resources.StorkRouteParams{
			Namespace:      server.Namespace,
			CRName:         server.Name,
			Component:      component,
			PrometheusPort: storkAgent.PrometheusPort,
		})
		if err := reconcileRoute(ctx, r.Client, r.Scheme, server, route); err != nil {
			logger.Error(err, "failed to reconcile Stork metrics Route")
		}
	}
	return nil
}

// updateDhcp4Status updates the CR status (replicas, hash, conditions, phase,
// instances) and returns how soon to collect the instances' status again.
func (r *KeaDhcp4ServerReconciler) updateDhcp4Status(ctx context.Context, server *keav1alpha1.KeaDhcp4Server, component, configHash string,
	readyReplicas int32, replicas *int32, haEnabled bool, held heldChanges) (time.Duration, error) {
	server.Status.ReadyReplicas = readyReplicas
	server.Status.ConfigHash = configHash
	server.Status.ConfigMapRef = dhcp4ConfigMapRef(server.Name, component, configHash, haEnabled)
	server.Status.ObservedGeneration = server.Generation
	clearDegraded(&server.Status.Conditions)

	// Compute NAD addresses from subnet + replica count.
	server.Status.NADAddresses = computeNADAddresses(nadSubnet(server), int(*replicas))

	workload, err := getWorkload(ctx, r.Client,
		types.NamespacedName{Name: resources.DeploymentName(server.Name, component), Namespace: server.Namespace}, haEnabled)
	if err != nil {
		return 0, err
	}
	recheck := reportInstances(ctx, instanceCollector{reader: r.reader(), exec: r.Exec, now: time.Now}, workload,
		server.Name, component, haEnabled, server.Generation, readyReplicas, *replicas, &server.Status.Conditions, &server.Status.Instances)
	reportHeldChanges(&server.Status.Conditions, server.Generation, held)
	setPhaseAndProgress(&server.Status.Conditions, &server.Status.Phase)

	if err := r.Status().Update(ctx, server); err != nil {
		return 0, fmt.Errorf("updating status: %w", err)
	}
	return recheck, nil
}

// renderDhcp4 renders and validates the configuration without writing it:
// one plan per HA ordinal, or the single standalone configuration.
func renderDhcp4(renderer *kea.Dhcp4ConfigRenderer, server *keav1alpha1.KeaDhcp4Server, replicas int32, haEnabled bool) (*haConfigPlan, []byte, leaseStoragePlan, error) {
	storage, err := planLeaseStorage(server.Spec.LeaseStorage, server.Spec.LeaseDatabase, haEnabled, replicas)
	if err != nil {
		return nil, nil, leaseStoragePlan{}, err
	}
	if haEnabled {
		plan, err := planHAConfigs(renderer, server.Spec.HighAvailability, replicas)
		return plan, nil, storage, err
	}
	configJSON, err := renderer.RenderJSON()
	return nil, configJSON, storage, err
}

// writeDhcp4Configs writes the rendered configuration under the names of its
// revision and returns its hash. The ConfigMaps keep the placeholder
// configuration (and the hash is taken from it, so a credential rotation is
// governed by the credentials revision, not by a configuration change). When
// credentials are referenced, the same configuration with the credentials
// rendered in also goes into an operator-owned Secret per ConfigMap, which the
// pods mount; its name carries the revision of the credentials in creds.
func (r *KeaDhcp4ServerReconciler) writeDhcp4Configs(ctx context.Context, server *keav1alpha1.KeaDhcp4Server,
	component string, labels map[string]string, plan *haConfigPlan, configJSON []byte, creds credentialSnapshot) (string, error) {
	if plan == nil {
		return writeStandaloneConfig(ctx, r.Client, r.Scheme, server, component, labels, configJSON, creds)
	}
	if err := r.applyHAConfigs(ctx, server, component, labels, plan); err != nil {
		return "", err
	}
	if creds.values != nil {
		rev, cred := resources.ShortRevision(plan.hash), resources.ShortRevision(creds.revision)
		staged := withCredentialsLabel(withConfigRevision(labels, rev), cred)
		for i, cfg := range plan.configs {
			if err := writeConfigSecret(ctx, r.Client, r.Scheme, server,
				resources.HAConfigSecretRevisionName(server.Name, component, i, rev, cred),
				resources.ConfigFileName(component), cfg, creds.values, staged); err != nil {
				return "", err
			}
		}
	}
	return plan.hash, nil
}

// dhcp4ConfigSecrets returns the configuration Secrets the pod template of
// this server names for a configuration hash and a credentials revision.
func dhcp4ConfigSecrets(server *keav1alpha1.KeaDhcp4Server, component, configHash, credentials string, replicas int32, haEnabled bool) []string {
	if haEnabled {
		return secretNames("", haConfigSecrets(server.Name, component, configHash, credentials, replicas))
	}
	return secretNames(standaloneConfigSecret(server.Name, component, configHash, credentials), nil)
}

// dhcp4ConfigMapRef returns the ConfigMap that holds the configuration
// rendered from the current spec. An HA server has one per ordinal and
// reports the name they share up to the ordinal, as before.
func dhcp4ConfigMapRef(crName, component, configHash string, haEnabled bool) string {
	if haEnabled {
		return resources.ConfigMapName(crName, component)
	}
	return resources.ConfigMapRevisionName(crName, component, resources.ShortRevision(configHash))
}

// applyHAConfigs writes the per-ordinal ConfigMaps of a rendered plan under
// names specific to the plan's revision, and returns the first write error.
// The ConfigMaps of the revision the StatefulSet references are never
// modified, so a pod restarted during a failed or partial write still reads
// one complete revision.
func (r *KeaDhcp4ServerReconciler) applyHAConfigs(
	ctx context.Context,
	server *keav1alpha1.KeaDhcp4Server,
	component string,
	labels map[string]string,
	plan *haConfigPlan,
) error {
	rev := resources.ShortRevision(plan.hash)
	staged := withConfigRevision(labels, rev)
	for i, configJSON := range plan.configs {
		cm := &corev1.ConfigMap{
			ObjectMeta: resources.ConfigMapMeta(resources.HAConfigMapRevisionName(server.Name, component, i, rev), server.Namespace, staged),
			Data: map[string]string{
				resources.ConfigFileName(component): string(configJSON),
			},
		}
		if err := reconcileResource(ctx, r.Client, r.Scheme, server, cm); err != nil {
			return fmt.Errorf("writing HA ConfigMap for ordinal %d: %w", i, err)
		}
	}
	return nil
}

// dhcp4ModeConflict reports a workload of the other kind (a Deployment when
// HA is requested, a StatefulSet when it is not) that this CR controls. It
// returns a description of the conflict, or "" when there is none. Objects
// with the same name that another owner controls are not this server's.
// dhcp4WorkloadConflict reports a requested change the running workload
// cannot take in place: a mode change (see dhcp4ModeConflict) or, for HA, a
// change of the lease claim templates, which a StatefulSet cannot update
// (submitting it would fail on every reconcile). It returns the condition
// reason and message, or "" when there is no conflict.
func (r *KeaDhcp4ServerReconciler) dhcp4WorkloadConflict(ctx context.Context, server *keav1alpha1.KeaDhcp4Server,
	component string, haEnabled bool, storage leaseStoragePlan) (string, string, error) {
	msg, err := r.dhcp4ModeConflict(ctx, server, component, haEnabled)
	if err != nil || msg != "" {
		return "ModeChangeRequiresMigration", msg, err
	}
	if !haEnabled {
		return "", "", nil
	}
	sts := &appsv1.StatefulSet{}
	key := types.NamespacedName{Name: resources.StatefulSetName(server.Name, component), Namespace: server.Namespace}
	if err := r.Get(ctx, key, sts); err != nil {
		if errors.IsNotFound(err) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("checking the StatefulSet's lease claims: %w", err)
	}
	if !metav1.IsControlledBy(sts, server) {
		return "", "", nil
	}
	if claimTemplateSignature(sts.Spec.VolumeClaimTemplates) == desiredClaimTemplateSignature(storage) {
		return "", "", nil
	}
	return "StorageChangeRequiresMigration", fmt.Sprintf("leaseStorage was changed, but StatefulSet %s cannot change its lease claims in place. "+
		"Delete it with foreground cascading deletion to recreate it with the new storage, preserving leases as described in "+
		"docs/ha.md (\"Preserving memfile leases\"); existing claims are retained. The running workload is left unchanged.", key.Name), nil
}

func (r *KeaDhcp4ServerReconciler) dhcp4ModeConflict(ctx context.Context, server *keav1alpha1.KeaDhcp4Server, component string, haEnabled bool) (string, error) {
	var other client.Object = &appsv1.StatefulSet{}
	kind, requested := kindStatefulSet, "standalone"
	if haEnabled {
		other, kind, requested = &appsv1.Deployment{}, kindDeployment, "high-availability"
	}
	key := types.NamespacedName{Name: resources.DeploymentName(server.Name, component), Namespace: server.Namespace}
	if err := r.Get(ctx, key, other); err != nil {
		if errors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("checking for an existing %s: %w", kind, err)
	}
	if !metav1.IsControlledBy(other, server) {
		return "", nil
	}
	return fmt.Sprintf("%s mode was requested, but %s %s from the other mode still serves this server. "+
		"Changing between standalone and high-availability requires a maintenance migration; "+
		"see docs/ha.md, \"Changing between standalone and HA\". The running workload is left unchanged.",
		requested, kind, key.Name), nil
}

// blockDhcp4ModeChange reports a refused mode change for a target that passed
// validation. Nothing is written or scaled, and the reconcile does not retry on its own: the next
// spec change, or the old workload going away, triggers it again.
func (r *KeaDhcp4ServerReconciler) blockDhcp4ModeChange(ctx context.Context, server *keav1alpha1.KeaDhcp4Server, reason, msg string) (ctrl.Result, error) {
	setCondition(&server.Status.Conditions, keav1alpha1.ConditionTypeConfigValid, "True", "ConfigRendered",
		"The requested configuration renders and its referenced credentials exist; it has not been started")
	setCondition(&server.Status.Conditions, keav1alpha1.ConditionTypeDegraded, "True", reason, msg)
	setCondition(&server.Status.Conditions, keav1alpha1.ConditionTypeReady, "False", reason, "The requested topology is not applied")
	markNotApplied(&server.Status.Conditions, server.Generation, reason, "The requested topology is not applied")
	server.Status.Phase = keav1alpha1.PhaseError
	if err := r.Status().Update(ctx, server); err != nil {
		return ctrl.Result{}, fmt.Errorf("updating status: %w", err)
	}
	r.Recorder.Event(server, corev1.EventTypeWarning, reason, msg)
	return ctrl.Result{}, nil
}

// failDhcp4Render records a specification that cannot be rendered and stops
// the reconcile before anything is written.
func (r *KeaDhcp4ServerReconciler) failDhcp4Render(ctx context.Context, server *keav1alpha1.KeaDhcp4Server, err error) (ctrl.Result, error) {
	changed := markConfigInvalid(&server.Status.Conditions, "RenderError", err.Error())
	markNotApplied(&server.Status.Conditions, server.Generation, reasonConfigurationInvalid,
		"The operator rejected the configuration; see the ConfigurationValid condition")
	server.Status.Phase = keav1alpha1.PhaseError
	if statusErr := r.Status().Update(ctx, server); statusErr != nil {
		log.FromContext(ctx).Error(statusErr, "failed to update status after config render error")
	}
	if changed {
		r.Recorder.Eventf(server, corev1.EventTypeWarning, "ConfigRenderError", "Failed to render configuration: %v", err)
	}
	return ctrl.Result{}, fmt.Errorf("rendering config: %w", err)
}

// failDhcp4Apply records a valid configuration that could not be written.
// status.configHash keeps the last applied revision, and the workload is not
// touched, so nothing claims the new configuration is running.
func (r *KeaDhcp4ServerReconciler) failDhcp4Apply(ctx context.Context, server *keav1alpha1.KeaDhcp4Server, err error) (ctrl.Result, error) {
	setCondition(&server.Status.Conditions, keav1alpha1.ConditionTypeConfigValid, "True", "ConfigRendered", "Configuration rendered successfully")
	setCondition(&server.Status.Conditions, keav1alpha1.ConditionTypeDegraded, "True", "ConfigApplyError", err.Error())
	markNotApplied(&server.Status.Conditions, server.Generation, "ConfigApplyError",
		"The configuration could not be written; see the Degraded condition")
	if statusErr := r.Status().Update(ctx, server); statusErr != nil {
		log.FromContext(ctx).Error(statusErr, "failed to update status after config apply error")
	}
	r.Recorder.Eventf(server, corev1.EventTypeWarning, "ConfigApplyError", "Failed to apply configuration: %v", err)
	return ctrl.Result{}, fmt.Errorf("applying config: %w", err)
}

// nadInterface returns the first non-standard network interface from the CR's
// interfaces-config. Standard interfaces like "eth0" and "*" are skipped since
// they don't require NAD IP assignment.
func nadInterface(server *keav1alpha1.KeaDhcp4Server) string {
	for _, iface := range server.Spec.InterfacesConfig.Interfaces {
		if iface != "*" && iface != "eth0" && iface != "lo" {
			return iface
		}
	}
	return ""
}

// nadSubnet returns the first subnet CIDR from the CR's subnet4 list.
// This is used to derive per-pod IP addresses on the NAD interface.
func nadSubnet(server *keav1alpha1.KeaDhcp4Server) string {
	if len(server.Spec.Subnet4) > 0 {
		return server.Spec.Subnet4[0].Subnet
	}
	return ""
}

// SetupWithManager sets up the controller with the Manager.
func (r *KeaDhcp4ServerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// Not on status-only updates: the status carries the time of each
		// collection, and every write would otherwise collect again at once.
		For(&keav1alpha1.KeaDhcp4Server{}, builder.WithPredicates(specOrMetadataChanged())).
		Owns(&appsv1.Deployment{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&monitoringv1.PodMonitor{}).
		Watches(&keav1alpha1.KeaStorkServer{}, handler.EnqueueRequestsFromMapFunc(
			enqueueStorkDependents(listStorkEnabledDhcp4, mgr.GetClient()))).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(dhcp4SecretMapFunc(mgr.GetClient()))).
		Complete(r)
}

// computeNADAddresses derives per-pod NAD IP addresses from a subnet CIDR and
// replica count. The formula matches the StatefulSet init script:
// IP = subnet_base + ordinal + 2 (e.g., for 192.168.50.0/24: pod 0 = .2, pod 1 = .3).
// Returns nil if the subnet is empty or unparseable.
func computeNADAddresses(subnetCIDR string, replicas int) []string {
	if subnetCIDR == "" || replicas == 0 {
		return nil
	}
	ip, _, err := net.ParseCIDR(subnetCIDR)
	if err != nil {
		return nil
	}
	ip = ip.To4()
	if ip == nil {
		return nil
	}
	addrs := make([]string, replicas)
	for i := 0; i < replicas; i++ {
		addr := make(net.IP, 4)
		copy(addr, ip)
		addr[3] += byte(i + 2)
		addrs[i] = addr.String()
	}
	return addrs
}

// dhcp4CredentialEnv builds the SecretKeyRef env vars for every database that
// references credentials and points the renderer at their placeholders.
func dhcp4CredentialEnv(server *keav1alpha1.KeaDhcp4Server, renderer *kea.Dhcp4ConfigRenderer) []corev1.EnvVar {
	var secretEnvVars []corev1.EnvVar

	if server.Spec.LeaseDatabase != nil && server.Spec.LeaseDatabase.CredentialsSecretRef != nil {
		envs, userPh, passPh := dbCredentialEnvVars("KEA_LEASE_DB", server.Spec.LeaseDatabase)
		secretEnvVars = append(secretEnvVars, envs...)
		renderer.LeaseDBCreds = kea.DBCredentials{User: userPh, Password: passPh}
	}
	if server.Spec.HostsDatabase != nil && server.Spec.HostsDatabase.CredentialsSecretRef != nil {
		envs, userPh, passPh := dbCredentialEnvVars("KEA_HOSTS_DB", server.Spec.HostsDatabase)
		secretEnvVars = append(secretEnvVars, envs...)
		renderer.HostsDBCreds = kea.DBCredentials{User: userPh, Password: passPh}
	}
	for i := range server.Spec.HostsDatabases {
		if server.Spec.HostsDatabases[i].CredentialsSecretRef != nil {
			prefix := fmt.Sprintf("KEA_HOSTS_DBS_%d", i)
			envs, userPh, passPh := dbCredentialEnvVars(prefix, &server.Spec.HostsDatabases[i])
			secretEnvVars = append(secretEnvVars, envs...)
			for len(renderer.HostsDBsCreds) <= i {
				renderer.HostsDBsCreds = append(renderer.HostsDBsCreds, kea.DBCredentials{})
			}
			renderer.HostsDBsCreds[i] = kea.DBCredentials{User: userPh, Password: passPh}
		}
	}
	return secretEnvVars
}

// dhcp4SecretMapFunc maps a Secret event to the KeaDhcp4Servers that depend
// on it: Stork-enabled servers for a Stork agent token Secret, and servers
// whose database credentials reference it.
func dhcp4SecretMapFunc(c client.Reader) handler.MapFunc {
	return anyOf(
		enqueueOnStorkTokenSecret(listStorkEnabledDhcp4, c),
		enqueueReferencingCRs(c, listDhcp4SecretRefs),
		enqueueControllingCR("KeaDhcp4Server"),
	)
}

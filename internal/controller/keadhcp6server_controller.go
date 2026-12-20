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
	"strings"
	"time"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// KeaDhcp6ServerReconciler reconciles a KeaDhcp6Server object.
type KeaDhcp6ServerReconciler struct {
	client.Client
	// APIReader reads without the manager's cache, which only holds Stork
	// agent pods. Nil falls back to the client.
	APIReader   client.Reader
	Scheme      *runtime.Scheme
	IsOpenShift bool
	Recorder    record.EventRecorder
	// Exec runs status-get in the Kea pods for their status; nil skips it.
	Exec PodExecutor
}

// +kubebuilder:rbac:groups=kea.openshift.io,resources=keadhcp6servers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kea.openshift.io,resources=keadhcp6servers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kea.openshift.io,resources=keadhcp6servers/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=podmonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=route.openshift.io,resources=routes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kea.openshift.io,resources=keastorkservers,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile reconciles the KeaDhcp6Server custom resource.
func (r *KeaDhcp6ServerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// 1. Fetch the CR.
	server := &keav1alpha1.KeaDhcp6Server{}
	if err := r.Get(ctx, req.NamespacedName, server); err != nil {
		if errors.IsNotFound(err) {
			logger.Info("KeaDhcp6Server resource not found, ignoring")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	logger.Info("reconciling KeaDhcp6Server", "name", server.Name)

	// Preserve legacy peer URLs on existing single-replica upgrades.
	component := "dhcp6"
	if server.Spec.HighAvailability != nil {
		haPort, _ := kea.HAListenerPort(server.Spec.HighAvailability, server.Spec.ControlSocket)
		fillPeerURLs(server.Spec.HighAvailability, server.Namespace, server.Name, component, haPort)
	}

	// 3. Build env var references for database credentials.
	renderer := kea.NewDhcp6ConfigRenderer(&server.Spec)
	secretEnvVars := dhcp6CredentialEnv(server, renderer)

	// Resolve the referenced credential Secrets. Their revision goes on the
	// pod template, so rotating one rolls the pods.
	credRevision, done, err := credentialsGate(ctx, r.Client, r.Recorder, server, &server.Status.Conditions, &server.Status.Phase, secretEnvVars)
	if done {
		return ctrl.Result{}, err
	}
	credValues, err := credentialValuesIfAny(ctx, r.Client, server.Namespace, secretEnvVars)
	if err != nil {
		return ctrl.Result{}, err
	}

	managed := server.Spec.HighAvailability != nil && server.Spec.Replicas != nil && *server.Spec.Replicas > 1
	var plan *haConfigPlan
	var configJSON []byte
	var storage leaseStoragePlan
	if managed {
		plan, storage, err = planDhcp6HA(renderer, server)
	} else {
		configJSON, storage, err = renderDhcp6(renderer, server)
	}
	if err != nil {
		changed := markConfigInvalid(&server.Status.Conditions, "RenderError", err.Error())
		server.Status.Phase = keav1alpha1.PhaseError
		if statusErr := r.Status().Update(ctx, server); statusErr != nil {
			logger.Error(statusErr, "failed to update status after config render error")
		}
		if changed {
			r.Recorder.Eventf(server, corev1.EventTypeWarning, "ConfigRenderError", "Failed to render configuration: %v", err)
		}
		return ctrl.Result{}, fmt.Errorf("rendering config: %w", err)
	}

	// 3. Compute config hash.
	setCondition(&server.Status.Conditions, keav1alpha1.ConditionTypeConfigValid, "True", "ConfigRendered", "Configuration rendered successfully")
	key := types.NamespacedName{Name: resources.DeploymentName(server.Name, component), Namespace: server.Namespace}
	other, err := getWorkload(ctx, r.Client, key, !managed)
	if err != nil {
		return ctrl.Result{}, err
	}
	if other != nil {
		return ctrl.Result{}, fmt.Errorf("DHCPv6 workload mode change requires a maintenance migration")
	}
	existing, err := getWorkload(ctx, r.Client, key, managed)
	if err != nil {
		return ctrl.Result{}, err
	}
	if sts, ok := existing.(*appsv1.StatefulSet); ok && claimTemplateSignature(sts.Spec.VolumeClaimTemplates) != desiredClaimTemplateSignature(storage) {
		return ctrl.Result{}, fmt.Errorf("DHCPv6 lease claim change requires a maintenance migration")
	}
	labels := resources.CommonLabels(server.Name, component)
	shared := &KeaDhcp4ServerReconciler{Client: r.Client, Scheme: r.Scheme, APIReader: r.APIReader}
	configHash, err := shared.writeDhcp4Configs(ctx, server, component, labels, plan, configJSON, credValues)
	if err != nil {
		return ctrl.Result{}, err
	}

	// 5. Reconcile ServiceAccount.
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

	// 6. Build and reconcile Deployment.
	replicas := server.Spec.Replicas
	if replicas == nil {
		one := int32(1)
		replicas = &one
	}

	pp := r.resolveDhcp6PodParams(server)
	durable := leasesDurable(server.Spec.LeaseDatabase, storage)
	reportLeasesDurable(&server.Status.Conditions, server.Spec.LeaseDatabase, storage)
	// The configuration as earlier template revisions rendered it, so that
	// the probe control socket alone does not restart held pods.
	hashes := configHashes{current: configHash}
	if existing != nil && !durable {
		hashes.preProbe = dhcp6PreProbeHash(renderer, server)
	}
	rollout := decideCredentialRollout(existing, credRevision, hashes, durable,
		server.Annotations[resources.ApproveCredentialRolloutAnnotation])
	hold := decideTemplateHold(existing, server, durable, hashes, rollout.stamp)
	reportRestartPending(&server.Status.Conditions, hold)
	reportCredentialRollout(&server.Status.Conditions, rollout)
	pp.podAnnotations = withCredentialsRevision(pp.podAnnotations, rollout.stamp)

	// Resolve Stork agent sidecar params (if enabled).
	storkAgent, err := r.resolveDhcp6StorkAgent(ctx, server)
	if err != nil {
		return ctrl.Result{}, err
	}

	if managed {
		params := dhcp4PodParams{image: pp.image, hostNetwork: pp.hostNetwork, nodeSelector: pp.nodeSelector, tolerations: pp.tolerations, affinity: pp.affinity, podAnnotations: pp.podAnnotations, tlsSecretName: pp.tlsSecretName, appliedCredentials: rollout.applied, templateHold: hold, existing: existing, leaseClaim: storage.claim, configFromSecret: credValues != nil}
		if _, err := shared.reconcileHAWorkload(ctx, server, component, params, replicas, configHash, storkAgent, server.Spec.HighAvailability, server.Spec.ControlSocket, server.Spec.Container, "", ""); err != nil {
			return ctrl.Result{}, err
		}
	} else {
		dp := resources.DeploymentParams{
			Namespace:          server.Namespace,
			CRName:             server.Name,
			Component:          component,
			Command:            resources.DefaultCommandForComponent(component),
			ConfigFileName:     resources.ConfigFileName(component),
			ConfigMapName:      resources.ConfigMapName(server.Name, component),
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
			StorkAgent:         storkAgent,
			ConfigSecretName:   configSecretName(credValues != nil, server.Name, component),
			LeaseClaimName:     storage.claimName,
		}
		deploy := resources.BuildDeployment(dp)
		withAppliedCredentials(deploy, rollout.applied)
		applyTemplateHold(deploy, hold)
		if err := reconcileResource(ctx, r.Client, r.Scheme, server, deploy); err != nil {
			return ctrl.Result{}, fmt.Errorf("reconciling Deployment: %w", err)
		}

	}
	// 7. Reconcile Service if control socket is HTTP.
	if err := r.reconcileDhcp6ControlService(ctx, server, component); err != nil {
		return ctrl.Result{}, err
	}

	// 8. Reconcile PodMonitor and Stork metrics Service (when stork is enabled).
	if err := r.reconcileDhcp6StorkMonitoring(ctx, server, component, storkAgent); err != nil {
		return ctrl.Result{}, err
	}

	// 9. Update status.
	recheck, err := r.updateDhcp6Status(ctx, server, component, configHash, replicas)
	if err != nil {
		return ctrl.Result{}, err
	}

	r.Recorder.Event(server, corev1.EventTypeNormal, "Reconciled", "Successfully reconciled KeaDhcp6Server")
	return ctrl.Result{RequeueAfter: recheck}, nil
}

// dhcp6PodParams holds resolved pod-level parameters for the Deployment builder.
type dhcp6PodParams struct {
	image          string
	hostNetwork    bool
	nodeSelector   map[string]string
	tolerations    []corev1.Toleration
	affinity       *corev1.Affinity
	podAnnotations map[string]string
	tlsSecretName  string
}

// resolveDhcp6PodParams extracts common pod parameters from the CR spec.
func (r *KeaDhcp6ServerReconciler) resolveDhcp6PodParams(server *keav1alpha1.KeaDhcp6Server) dhcp6PodParams {
	pp := dhcp6PodParams{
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

// resolveDhcp6StorkAgent resolves the Stork agent sidecar params (if enabled),
// auto-discovering the Stork server when no explicit serverURL is configured.
func (r *KeaDhcp6ServerReconciler) resolveDhcp6StorkAgent(ctx context.Context, server *keav1alpha1.KeaDhcp6Server) (*resources.StorkSidecarParams, error) {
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

// reconcileDhcp6ControlService reconciles the control-socket Service when the
// control socket uses HTTP.
func (r *KeaDhcp6ServerReconciler) reconcileDhcp6ControlService(ctx context.Context, server *keav1alpha1.KeaDhcp6Server, component string) error {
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

// reconcileDhcp6StorkMonitoring reconciles the PodMonitor, Stork metrics Service
// and (on OpenShift) the metrics Route when the Stork agent is enabled, and
// deletes them when it is disabled.
func (r *KeaDhcp6ServerReconciler) reconcileDhcp6StorkMonitoring(ctx context.Context, server *keav1alpha1.KeaDhcp6Server, component string, storkAgent *resources.StorkSidecarParams) error {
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

// updateDhcp6Status updates the CR status (replicas, hash, conditions, phase,
// instances) and returns how soon to collect the instances' status again.
func (r *KeaDhcp6ServerReconciler) updateDhcp6Status(ctx context.Context, server *keav1alpha1.KeaDhcp6Server, component, configHash string, replicas *int32) (time.Duration, error) {
	managed := server.Spec.HighAvailability != nil && *replicas > 1
	var readyReplicas int32
	deployKey := types.NamespacedName{
		Name:      resources.DeploymentName(server.Name, component),
		Namespace: server.Namespace,
	}
	workload, err := getWorkload(ctx, r.Client, deployKey, managed)
	if err != nil {
		return 0, err
	}
	switch w := workload.(type) {
	case *appsv1.StatefulSet:
		readyReplicas = w.Status.ReadyReplicas
	case *appsv1.Deployment:
		readyReplicas = w.Status.ReadyReplicas
	}

	server.Status.ReadyReplicas = readyReplicas
	server.Status.ConfigHash = configHash
	server.Status.ConfigMapRef = resources.ConfigMapName(server.Name, component)
	if managed {
		server.Status.ConfigMapRef = resources.HAConfigMapRevisionName(server.Name, component, 0, resources.ShortRevision(configHash))
	}
	server.Status.ObservedGeneration = server.Generation
	clearDegraded(&server.Status.Conditions)

	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	recheck := reportInstances(ctx, instanceCollector{reader: reader, exec: r.Exec, now: time.Now}, workload,
		server.Name, component, server.Spec.HighAvailability != nil, readyReplicas, *replicas,
		&server.Status.Conditions, &server.Status.Instances)
	setPhaseAndProgress(&server.Status.Conditions, &server.Status.Phase)

	if err := r.Status().Update(ctx, server); err != nil {
		return 0, fmt.Errorf("updating status: %w", err)
	}
	return recheck, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *KeaDhcp6ServerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// Not on status-only updates: the status carries the time of each
		// collection, and every write would otherwise collect again at once.
		For(&keav1alpha1.KeaDhcp6Server{}, builder.WithPredicates(specOrMetadataChanged())).
		Owns(&appsv1.Deployment{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&monitoringv1.PodMonitor{}).
		Watches(&keav1alpha1.KeaStorkServer{}, handler.EnqueueRequestsFromMapFunc(
			enqueueStorkDependents(listStorkEnabledDhcp6, mgr.GetClient()))).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(anyOf(
			enqueueOnStorkTokenSecret(listStorkEnabledDhcp6, mgr.GetClient()),
			enqueueReferencingCRs(mgr.GetClient(), listDhcp6SecretRefs),
			enqueueControllingCR("KeaDhcp6Server")))).
		Complete(r)
}

// dhcp6CredentialEnv builds the SecretKeyRef env vars for every database that
// references credentials and points the renderer at their placeholders.
func dhcp6CredentialEnv(server *keav1alpha1.KeaDhcp6Server, renderer *kea.Dhcp6ConfigRenderer) []corev1.EnvVar {
	var secretEnvVars []corev1.EnvVar

	if dbs := peerLeaseDBs(server); dbs != nil {
		for i, db := range dbs {
			envs, _, _ := dbCredentialEnvVars(fmt.Sprintf("KEA_LEASE_DB_%d", i), db)
			secretEnvVars = append(secretEnvVars, envs...)
		}
	} else if server.Spec.LeaseDatabase != nil && server.Spec.LeaseDatabase.CredentialsSecretRef != nil {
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

// renderDhcp6 validates the lease storage and renders the configuration. The
// This path handles Deployments, so only standalone storage
// (ExistingClaim) applies.
func renderDhcp6(renderer *kea.Dhcp6ConfigRenderer, server *keav1alpha1.KeaDhcp6Server) ([]byte, leaseStoragePlan, error) {
	replicas := int32(1)
	if server.Spec.Replicas != nil {
		replicas = *server.Spec.Replicas
	}
	// All replicas of a Deployment share one rendered HA identity.
	if server.Spec.HighAvailability != nil && replicas > 1 {
		return nil, leaseStoragePlan{}, fmt.Errorf("DHCPv6 HA replicas would share this-server-name; configure one server per resource")
	}
	storage, err := planLeaseStorage(server.Spec.LeaseStorage, server.Spec.LeaseDatabase, false, replicas)
	if err != nil {
		return nil, leaseStoragePlan{}, err
	}
	configJSON, err := renderer.RenderJSON()
	return configJSON, storage, err
}

func planDhcp6HA(renderer *kea.Dhcp6ConfigRenderer, server *keav1alpha1.KeaDhcp6Server) (*haConfigPlan, leaseStoragePlan, error) {
	s := server.Spec
	ha := s.HighAvailability
	if ha == nil || s.Replicas == nil || *s.Replicas != 2 || len(ha.Peers) != 2 || ha.Mode != "hot-standby" || ha.Peers[0].Role != "primary" || ha.Peers[1].Role != "standby" {
		return nil, leaseStoragePlan{}, fmt.Errorf("managed DHCPv6 requires two hot-standby peers ordered primary, standby")
	}
	var perPeer haConfigRenderer = renderer
	db := s.LeaseDatabase
	if db != nil && db.Type == keav1alpha1.DatabaseTypePostgreSQL {
		dbs := peerLeaseDBs(server)
		if len(dbs) != 2 || dbs[0].Name == dbs[1].Name || dbs[0].CredentialsSecretRef.Name == dbs[1].CredentialsSecretRef.Name {
			return nil, leaseStoragePlan{}, fmt.Errorf("DHCPv6 HA PostgreSQL requires distinct database and credential Secret names using {peer}")
		}
		for _, d := range dbs {
			if len(d.Name) > 63 {
				return nil, leaseStoragePlan{}, fmt.Errorf("expanded PostgreSQL name exceeds 63 bytes")
			}
		}
		perPeer = peerRenderer{renderer, dbs}
		db = nil // The per-peer claim persists the DUID, not database leases.
	}
	storage, err := planLeaseStorage(s.LeaseStorage, db, true, 2)
	if err != nil {
		return nil, storage, err
	}
	if storage.claim == nil {
		return nil, storage, fmt.Errorf("managed DHCPv6 requires ClaimTemplate for persistent DUID and leases")
	}
	plan, err := planHAConfigs(perPeer, ha, 2)
	return plan, storage, err
}

func peerLeaseDBs(s *keav1alpha1.KeaDhcp6Server) []*keav1alpha1.DatabaseConfig {
	db, ha := s.Spec.LeaseDatabase, s.Spec.HighAvailability
	if db == nil || db.Type != keav1alpha1.DatabaseTypePostgreSQL || db.CredentialsSecretRef == nil || ha == nil || len(ha.Peers) != 2 || s.Spec.Replicas == nil || *s.Spec.Replicas != 2 {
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
	base *kea.Dhcp6ConfigRenderer
	dbs  []*keav1alpha1.DatabaseConfig
}

func (p peerRenderer) RenderJSONWithServerName(name string) ([]byte, error) {
	for i, peer := range p.base.Spec.HighAvailability.Peers {
		if peer.Name == name {
			r := *p.base
			r.Spec = p.base.Spec.DeepCopy()
			r.Spec.LeaseDatabase = p.dbs[i]
			_, user, password := dbCredentialEnvVars(fmt.Sprintf("KEA_LEASE_DB_%d", i), p.dbs[i])
			r.LeaseDBCreds = kea.DBCredentials{User: user, Password: password}
			return r.RenderJSONWithServerName(name)
		}
	}
	return nil, fmt.Errorf("unknown DHCPv6 peer %q", name)
}

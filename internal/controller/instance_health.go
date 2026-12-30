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
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// The operator reads status-get from each Kea pod through the Kubernetes exec
// API: the probe control socket only listens on loopback, which also works
// for pods on a NAD or on the host network, and Kea reports HA state as each
// server sees it over its own connection to its peer.
//
// The exec grant is in the namespaced permissions of the CSV (see
// config/rbac/pod_exec_role.yaml), so OLM scopes it to the OperatorGroup's
// target namespaces. Where it does not reach, collection is denied and the
// status says so (Unknown), nothing else changes.

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get

const (
	// statusPollInterval is how often an HA server, or a server that is not
	// ready, has its pods' status collected again. Nothing else tells the
	// operator about a change of HA state.
	statusPollInterval = 30 * time.Second
	// execTimeout bounds one status collection from one pod.
	execTimeout = 10 * time.Second
	// maxExecOutput bounds what the operator reads from one exec.
	maxExecOutput = 64 << 10
	// maxMessage bounds an error message copied into the status.
	maxMessage = 300
)

// Reasons of instance health and of the HADegraded condition, besides
// health's readiness reasons.
const (
	reasonKeaNotRunning           = "KeaNotRunning"
	reasonStatusCollectionDenied  = "StatusCollectionDenied"
	reasonStatusCollectionFailed  = "StatusCollectionFailed"
	reasonPeerCommunicationLost   = "PeerCommunicationInterrupted"
	reasonPeersInTouch            = "PeersInTouch"
	reasonNoHAStatus              = "NoHAStatusCollected"
	reasonProbeSocketPending      = "RestartPending"
	reasonReadyReplicasNotReached = "DeploymentProgressing"
)

// Condition status values, workload kinds, and the Ready reason of a
// server whose replicas are all ready.
const (
	kindStatefulSet       = "StatefulSet"
	kindDeployment        = "Deployment"
	reasonDeploymentReady = "DeploymentReady"

	condTrue    = string(metav1.ConditionTrue)
	condFalse   = string(metav1.ConditionFalse)
	condUnknown = string(metav1.ConditionUnknown)
)

// PodExecutor runs a command in a container and returns its standard output.
type PodExecutor interface {
	Exec(ctx context.Context, namespace, pod, container string, command []string) ([]byte, error)
}

// NewPodExecutor returns a PodExecutor using the Kubernetes exec API.
func NewPodExecutor(cfg *rest.Config) (PodExecutor, error) {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &restPodExecutor{cfg: cfg, client: cs.CoreV1().RESTClient()}, nil
}

type restPodExecutor struct {
	cfg    *rest.Config
	client rest.Interface
}

func (e *restPodExecutor) Exec(ctx context.Context, namespace, pod, container string, command []string) ([]byte, error) {
	return e.ExecUpTo(ctx, namespace, pod, container, command, maxExecOutput)
}

// largeOutputExecutor is a PodExecutor that can return more than
// maxExecOutput of a command's standard output.
type largeOutputExecutor interface {
	ExecUpTo(ctx context.Context, namespace, pod, container string, command []string, max int) ([]byte, error)
}

// ExecUpTo is Exec keeping up to max bytes of standard output.
func (e *restPodExecutor) ExecUpTo(ctx context.Context, namespace, pod, container string, command []string, max int) ([]byte, error) {
	req := e.client.Post().Resource("pods").Namespace(namespace).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: container, Command: command, Stdout: true, Stderr: true},
			scheme.ParameterCodec)
	spdy, err := remotecommand.NewSPDYExecutor(e.cfg, "POST", req.URL())
	if err != nil {
		return nil, err
	}
	ws, err := remotecommand.NewWebSocketExecutor(e.cfg, "GET", req.URL().String())
	if err != nil {
		return nil, err
	}
	exec, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return nil, err
	}
	stdout, stderr := &cappedBuffer{max: max}, &cappedBuffer{max: maxMessage}
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: stdout, Stderr: stderr}); err != nil {
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return nil, fmt.Errorf("%w: %s", err, s)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

// cappedBuffer keeps the first max bytes written to it.
type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room > 0 {
		if len(p) > room {
			b.Buffer.Write(p[:room])
		} else {
			b.Buffer.Write(p)
		}
	}
	return len(p), nil
}

// instanceCollector collects the status of a server's Kea pods.
type instanceCollector struct {
	// reader must not be the manager's cache, which only holds Stork agent
	// pods.
	reader client.Reader
	exec   PodExecutor
	now    func() time.Time
}

// collect returns the status of each pod, in order.
func (c instanceCollector) collect(ctx context.Context, pods []rolloutPod, component string, ha bool) []keav1alpha1.InstanceStatus {
	if len(pods) == 0 {
		return nil
	}
	out := make([]keav1alpha1.InstanceStatus, 0, len(pods))
	for _, p := range pods {
		out = append(out, c.instance(ctx, p.pod, component, ha))
	}
	return out
}

// pods returns the pods that workload (a Deployment or StatefulSet the CR
// controls) controls and that are not being deleted, ordered by name, each
// with whether it belongs to the workload's latest revision. Pods that the
// workload does not control are ignored, whatever their labels.
func (c instanceCollector) pods(ctx context.Context, workload client.Object, crName, component string) ([]rolloutPod, error) {
	var pods corev1.PodList
	if err := c.reader.List(ctx, &pods, client.InNamespace(workload.GetNamespace()),
		client.MatchingLabels(resources.CommonLabels(crName, component))); err != nil {
		return nil, fmt.Errorf("listing pods: %w", err)
	}
	sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
	var out []rolloutPod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		owned, latest, err := c.controls(ctx, workload, pod)
		if err != nil {
			return nil, err
		}
		if !owned {
			logf.FromContext(ctx).Info("ignoring a pod with the workload's labels that the workload does not control", "pod", pod.Name)
			continue
		}
		out = append(out, rolloutPod{pod: pod, latest: latest})
	}
	return out, nil
}

// controls reports whether workload is the pod's controller: directly for a
// StatefulSet, through a ReplicaSet it controls for a Deployment. latest
// reports whether the pod belongs to the workload's latest revision.
func (c instanceCollector) controls(ctx context.Context, workload client.Object, pod *corev1.Pod) (owned, latest bool, err error) {
	ref := metav1.GetControllerOf(pod)
	if ref == nil {
		return false, false, nil
	}
	switch w := workload.(type) {
	case *appsv1.StatefulSet:
		if ref.Kind != kindStatefulSet || ref.UID != w.UID {
			return false, false, nil
		}
		return true, latestStatefulSetPod(w, pod), nil
	case *appsv1.Deployment:
		if ref.Kind != "ReplicaSet" {
			return false, false, nil
		}
		var rs appsv1.ReplicaSet
		if err := c.reader.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: ref.Name}, &rs); err != nil {
			if apierrors.IsNotFound(err) {
				return false, false, nil
			}
			return false, false, fmt.Errorf("reading ReplicaSet %s: %w", ref.Name, err)
		}
		rsRef := metav1.GetControllerOf(&rs)
		if rs.UID != ref.UID || rsRef == nil || rsRef.Kind != kindDeployment || rsRef.UID != w.UID {
			return false, false, nil
		}
		return true, latestReplicaSet(w, &rs), nil
	}
	return false, false, nil
}

// instance collects one pod's status.
func (c instanceCollector) instance(ctx context.Context, pod *corev1.Pod, component string, ha bool) keav1alpha1.InstanceStatus {
	st := keav1alpha1.InstanceStatus{Pod: pod.Name, ObservedTime: c.now().UTC().Format(time.RFC3339)}
	notReady := func(reason, msg string) keav1alpha1.InstanceStatus {
		st.Health, st.Reason, st.Message = keav1alpha1.InstanceHealthNotReady, reason, msg
		return st
	}
	unknown := func(reason, msg string) keav1alpha1.InstanceStatus {
		st.Health, st.Reason, st.Message = keav1alpha1.InstanceHealthUnknown, reason, truncate(msg)
		return st
	}

	if running, msg := keaContainerRunning(pod, component); !running {
		return notReady(reasonKeaNotRunning, msg)
	}
	s, noAnswer, err := c.keaStatus(ctx, pod, component)
	switch {
	case noAnswer:
		return notReady(health.ReasonNotResponding, truncate(fmt.Sprintf("no answer to status-get on the probe control socket: %v", err)))
	case err != nil && isForbidden(err):
		return unknown(reasonStatusCollectionDenied, "the operator is not allowed to exec into this pod to run status-get: "+err.Error())
	case err != nil:
		return unknown(reasonStatusCollectionFailed, err.Error())
	}
	if a := health.Assess(s, health.ChecksDHCPService(component), ha); !a.Ready {
		notReady(a.Reason, a.Message)
	} else {
		st.Health = keav1alpha1.InstanceHealthReady
	}
	if len(s.Args.HA) > 0 {
		st.HA = haStatus(s.Args.HA[0])
	}
	return st
}

// keaStatus runs status-get in the pod's Kea container. noAnswer reports
// that the command ran and failed: the operator did reach the pod, and it
// is Kea that gave no answer. That is an observation of the server, not a
// failed collection; err then says how the command failed.
func (c instanceCollector) keaStatus(ctx context.Context, pod *corev1.Pod, component string) (s *health.Status, noAnswer bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	out, err := c.exec.Exec(ctx, pod.Namespace, pod.Name, component, health.StatusCommand(health.Port(component)))
	if err != nil {
		var exit utilexec.ExitError
		if !isForbidden(err) && errors.As(err, &exit) && exit.Exited() {
			return nil, true, err
		}
		if isForbidden(err) {
			return nil, false, err
		}
		return nil, false, fmt.Errorf("running status-get in the pod: %w", err)
	}
	s, err = health.Parse(out)
	return s, false, err
}

func haStatus(h health.HAStatus) *keav1alpha1.InstanceHAStatus {
	local := h.Servers.Local
	out := &keav1alpha1.InstanceHAStatus{ServerName: local.Name, Role: local.Role, State: local.State}
	if r := h.Servers.Remote; r != nil {
		out.PeerName, out.PeerRole, out.PeerLastState = r.Name, r.Role, r.LastState
		out.CommunicationInterrupted = r.CommunicationInterrupted
		out.PeerObservationAgeSeconds = r.Age
	}
	return out
}

// keaContainerRunning reports whether the pod's Kea container is running, and
// otherwise why not.
func keaContainerRunning(pod *corev1.Pod, container string) (bool, string) {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != container {
			continue
		}
		switch {
		case cs.State.Running != nil:
			return true, ""
		case cs.State.Waiting != nil:
			return false, fmt.Sprintf("the %s container is waiting (%s), %d restarts", container, cs.State.Waiting.Reason, cs.RestartCount)
		case cs.State.Terminated != nil:
			return false, fmt.Sprintf("the %s container terminated (%s, exit code %d)", container,
				cs.State.Terminated.Reason, cs.State.Terminated.ExitCode)
		}
	}
	return false, fmt.Sprintf("the pod is %s and its %s container has not started", pod.Status.Phase, container)
}

// isForbidden recognizes an exec refused by authorization. A refused exec
// upgrade is not always returned as a typed API error.
func isForbidden(err error) bool {
	return apierrors.IsForbidden(err) || strings.Contains(strings.ToLower(err.Error()), "forbidden")
}

func truncate(s string) string {
	if len(s) > maxMessage {
		return s[:maxMessage] + "..."
	}
	return s
}

// notReadyPriority orders instance reasons from the most to the least
// fundamental, for the Ready condition's reason.
var notReadyPriority = []string{
	reasonKeaNotRunning,
	health.ReasonNotResponding,
	health.ReasonStatusGetFailed,
	health.ReasonDatabaseUnavailable,
	health.ReasonSocketsNotReady,
	health.ReasonServiceDisabled,
	health.ReasonHAStateUnknown,
	health.ReasonHAJoining,
}

// readyCondition decides the Ready condition from the workload's ready
// replicas, which the readiness probes decide, and names the cause from the
// collected instance status when they fall short.
func readyCondition(readyReplicas, desired int32, instances []keav1alpha1.InstanceStatus) (status, reason, message string) {
	if readyReplicas > 0 && readyReplicas == desired {
		return condTrue, reasonDeploymentReady, "All replicas are ready"
	}
	message = fmt.Sprintf("%d/%d replicas ready", readyReplicas, desired)
	var details []string
	best := len(notReadyPriority)
	for _, in := range instances {
		if in.Health != keav1alpha1.InstanceHealthNotReady {
			continue
		}
		details = append(details, fmt.Sprintf("%s: %s", in.Pod, in.Message))
		for i, r := range notReadyPriority {
			if r == in.Reason && i < best {
				best = i
			}
		}
	}
	if best == len(notReadyPriority) {
		return condFalse, reasonReadyReplicasNotReached, message
	}
	return condFalse, notReadyPriority[best], message + "; " + strings.Join(details, "; ")
}

// haDegradedCondition decides HADegraded from the collected instance status.
func haDegradedCondition(instances []keav1alpha1.InstanceStatus) (status, reason, message string) {
	var interrupted, failed []string
	failReason, reported := "", 0
	for _, in := range instances {
		if in.HA != nil {
			reported++
			if h := in.HA; h.CommunicationInterrupted {
				age := "unknown"
				if h.PeerObservationAgeSeconds != nil {
					age = fmt.Sprintf("%ds", *h.PeerObservationAgeSeconds)
				}
				interrupted = append(interrupted, fmt.Sprintf(
					"%s (server %s, state %s) reports communication with %s interrupted; its last observation of %s (state %s) was %s old at %s",
					in.Pod, h.ServerName, h.State, h.PeerName, h.PeerName, h.PeerLastState, age, in.ObservedTime))
			}
			continue
		}
		if in.Health == keav1alpha1.InstanceHealthUnknown {
			failed = append(failed, in.Pod+": "+in.Message)
			if failReason != reasonStatusCollectionDenied {
				failReason = in.Reason
			}
		}
	}
	switch {
	case len(interrupted) > 0:
		return condTrue, reasonPeerCommunicationLost, strings.Join(interrupted, "; ")
	case len(failed) > 0:
		return condUnknown, failReason, "the HA status of some servers could not be collected: " + strings.Join(failed, "; ")
	case reported == 0:
		return condUnknown, reasonNoHAStatus, "no running server reported HA status"
	}
	return condFalse, reasonPeersInTouch, fmt.Sprintf("%d HA servers report they are in touch with their peers", reported)
}

// firstProbeRevision is the first template revision whose pods have the
// probe control socket.
const firstProbeRevision = 6

// probeSocketPending reports whether the workload's pods still run a template
// revision without the probe control socket (a memfile workload held back
// on upgrade): there is nothing to collect until they restart.
func probeSocketPending(workload client.Object) bool {
	rev := workload.GetAnnotations()[resources.TemplateRevisionAnnotation]
	if rev == "" {
		rev = resources.LegacyTemplateRevision
	}
	n, err := strconv.Atoi(rev)
	return err == nil && n < firstProbeRevision
}

// reportInstances lists the workload's pods, collects their status into
// instances, and sets Ready, ConfigurationApplied and, for an HA server,
// HADegraded. Without an executor, or while the pods have no probe socket
// yet, it sets Ready from the replica counts only, as before. It returns how
// soon to look again (0: only on the next event).
func reportInstances(ctx context.Context, c instanceCollector, workload client.Object, crName, component string,
	ha bool, generation int64, readyReplicas, desired int32, conditions *[]keav1alpha1.ConditionStatus,
	instances *[]keav1alpha1.InstanceStatus) time.Duration {
	var pods []rolloutPod
	var podsErr error
	if workload != nil {
		if pods, podsErr = c.pods(ctx, workload, crName, component); podsErr != nil {
			logf.FromContext(ctx).Error(podsErr, "listing the Kea pods")
		}
	}

	applied, reason, msg := configAppliedCondition(workload, pods, desired, component)
	if podsErr != nil {
		applied, reason, msg = condUnknown, reasonStatusCollectionFailed, truncate(podsErr.Error())
	}
	setConfigApplied(conditions, generation, applied, reason, msg)

	recheck := reportHealth(ctx, c, workload, pods, podsErr, component, ha, readyReplicas, desired, conditions, instances)
	// Nothing tells the operator that a pod of the latest revision became
	// ready or failed while Ready stays True on the earlier revision's pods.
	if applied != condTrue {
		recheck = statusPollInterval
	}
	return recheck
}

// reportHealth collects the pods' status into instances and sets Ready and,
// for an HA server, HADegraded.
func reportHealth(ctx context.Context, c instanceCollector, workload client.Object, pods []rolloutPod, podsErr error,
	component string, ha bool, readyReplicas, desired int32, conditions *[]keav1alpha1.ConditionStatus,
	instances *[]keav1alpha1.InstanceStatus) time.Duration {
	if c.exec == nil || workload == nil {
		*instances = nil
		status, reason, msg := readyCondition(readyReplicas, desired, nil)
		setCondition(conditions, keav1alpha1.ConditionTypeReady, status, reason, msg)
		return 0
	}
	if probeSocketPending(workload) {
		*instances = nil
		status, reason, msg := readyCondition(readyReplicas, desired, nil)
		setCondition(conditions, keav1alpha1.ConditionTypeReady, status, reason, msg)
		if ha {
			setCondition(conditions, keav1alpha1.ConditionTypeHADegraded, condUnknown, reasonProbeSocketPending,
				"the pods run a template revision without the probe control socket; their HA status is collected once they "+
					"restart with the current template (see RestartPending)")
		} else {
			removeCondition(conditions, keav1alpha1.ConditionTypeHADegraded)
		}
		return 0
	}
	collected := c.collect(ctx, pods, component, ha)
	*instances = collected
	status, reason, msg := readyCondition(readyReplicas, desired, collected)
	setCondition(conditions, keav1alpha1.ConditionTypeReady, status, reason, msg)
	if ha {
		hs, hr, hm := haDegradedCondition(collected)
		if podsErr != nil {
			hs, hr, hm = condUnknown, reasonStatusCollectionFailed, truncate(podsErr.Error())
		}
		setCondition(conditions, keav1alpha1.ConditionTypeHADegraded, hs, hr, hm)
	} else {
		removeCondition(conditions, keav1alpha1.ConditionTypeHADegraded)
	}
	if ha || status != condTrue {
		return statusPollInterval
	}
	return 0
}

// setPhaseAndProgress sets the phase and Progressing from Ready, as the
// controllers did before instance status existed.
func setPhaseAndProgress(conditions *[]keav1alpha1.ConditionStatus, phase *string) {
	if c := findCondition(*conditions, keav1alpha1.ConditionTypeReady); c != nil && c.Status == condTrue {
		*phase = keav1alpha1.PhaseRunning
		setCondition(conditions, keav1alpha1.ConditionTypeProgressing, condFalse, "DeploymentComplete", "Deployment is complete")
		return
	}
	*phase = keav1alpha1.PhaseProgressing
	setCondition(conditions, keav1alpha1.ConditionTypeProgressing, condTrue, "DeploymentProgressing", "Waiting for replicas")
}

// specOrMetadataChanged passes creations, deletions, and updates that change
// the spec (generation), annotations (such as the restart approvals) or labels.
func specOrMetadataChanged() predicate.Predicate {
	return predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}, predicate.LabelChangedPredicate{})
}

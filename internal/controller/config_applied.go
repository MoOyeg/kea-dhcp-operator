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
	"fmt"
	"regexp"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// ConfigurationApplied tells whether the pods run the latest revision of the
// workload: the pod template the operator last wrote, which carries the
// latest configuration. Ready cannot tell: while the latest revision rolls
// out, and when Kea rejects it, pods of the previous revision keep serving
// and Ready stays True.
//
// A pod belongs to the latest revision by the workload controller's own
// bookkeeping (the Deployment's ReplicaSet revision, the StatefulSet's update
// revision), never by its readiness, so a ready pod of an earlier revision
// cannot make the latest one look applied, and a failure of an earlier
// revision does not carry over to a newer one.

// Reasons of the ConfigurationApplied condition.
const (
	reasonRevisionProgressing = "RevisionProgressing"
	reasonRevisionFailed      = "RevisionFailed"
	reasonRevisionApplied     = "RevisionApplied"
	// reasonCredentialsRolloutPending: the pods run the latest revision,
	// which still carries the credentials from before a rotation.
	reasonCredentialsRolloutPending = "CredentialsRolloutPending"
	// reasonGenerationUnverified: the pods keep a template from a release
	// that did not record which generation it rendered.
	reasonGenerationUnverified = "AppliedGenerationUnknown"
)

const (
	// deploymentRevisionAnnotation is the revision the Deployment controller
	// records on a Deployment and on each of its ReplicaSets.
	deploymentRevisionAnnotation = "deployment.kubernetes.io/revision"
	// maxKeaDiagnostic bounds the Kea error quoted for one pod.
	maxKeaDiagnostic = 600
	// reasonProgressDeadlineExceeded is the Deployment controller's reason
	// for a rollout that made no progress within progressDeadlineSeconds.
	reasonProgressDeadlineExceeded = "ProgressDeadlineExceeded"
)

// rolloutPod is a pod the workload controls, and whether it belongs to the
// workload's latest revision.
type rolloutPod struct {
	pod    *corev1.Pod
	latest bool
}

// workloadRevision names the workload's latest revision and reports whether
// the workload controller has caught up with the latest pod template. Until
// it has, the revision recorded on the workload is the previous one.
func workloadRevision(workload client.Object) (name string, observed bool) {
	switch w := workload.(type) {
	case *appsv1.Deployment:
		rev := w.Annotations[deploymentRevisionAnnotation]
		return "Deployment revision " + rev, w.Status.ObservedGeneration >= w.Generation && rev != ""
	case *appsv1.StatefulSet:
		return "StatefulSet revision " + w.Status.UpdateRevision,
			w.Status.ObservedGeneration >= w.Generation && w.Status.UpdateRevision != ""
	}
	return "", false
}

// latestStatefulSetPod reports whether a pod of sts runs its update revision.
func latestStatefulSetPod(sts *appsv1.StatefulSet, pod *corev1.Pod) bool {
	rev := sts.Status.UpdateRevision
	return rev != "" && pod.Labels[appsv1.ControllerRevisionHashLabelKey] == rev
}

// latestReplicaSet reports whether rs, a ReplicaSet of deploy, holds its
// latest revision.
func latestReplicaSet(deploy *appsv1.Deployment, rs *appsv1.ReplicaSet) bool {
	rev := deploy.Annotations[deploymentRevisionAnnotation]
	return rev != "" && rs.Annotations[deploymentRevisionAnnotation] == rev
}

// configAppliedCondition decides ConfigurationApplied from the workload and
// the pods it controls.
func configAppliedCondition(workload client.Object, pods []rolloutPod, desired int32, component string) (status, reason, message string) {
	if workload == nil {
		return condFalse, reasonRevisionProgressing, "The workload has not been created yet"
	}
	revision, observed := workloadRevision(workload)
	if !observed {
		return condFalse, reasonRevisionProgressing, fmt.Sprintf(
			"Waiting for the %s controller to pick up the latest pod template", workloadKind(workload))
	}

	var failed, pending, previous []string
	var latestReady int32
	for _, p := range pods {
		ready := podReady(p.pod)
		switch {
		case !p.latest:
			if ready {
				previous = append(previous, p.pod.Name)
			}
		case ready:
			latestReady++
		default:
			if why := revisionFailure(p.pod, component); why != "" {
				failed = append(failed, p.pod.Name+": "+why)
			} else {
				pending = append(pending, p.pod.Name)
			}
		}
	}
	serving := ""
	if len(previous) > 0 {
		serving = ". Pods of an earlier revision are still serving: " + strings.Join(previous, ", ")
	}

	switch {
	case len(failed) > 0:
		return condFalse, reasonRevisionFailed, fmt.Sprintf("%s failed to start: %s%s", revision, strings.Join(failed, "; "), serving)
	case deadlineExceeded(workload) != "" && latestReady < desired:
		return condFalse, reasonRevisionFailed, fmt.Sprintf("%s made no progress: %s%s", revision, deadlineExceeded(workload), serving)
	case latestReady >= desired:
		return condTrue, reasonRevisionApplied, fmt.Sprintf("All %d replicas run %s and are ready", desired, revision)
	}
	msg := fmt.Sprintf("%d/%d replicas run %s and are ready", latestReady, desired, revision)
	if len(pending) > 0 {
		msg += "; starting: " + strings.Join(pending, ", ")
	}
	return condFalse, reasonRevisionProgressing, msg + serving
}

// workloadKind names the kind of a Deployment or StatefulSet.
func workloadKind(workload client.Object) string {
	if _, ok := workload.(*appsv1.StatefulSet); ok {
		return kindStatefulSet
	}
	return kindDeployment
}

// deadlineExceeded returns the Deployment controller's message when the
// rollout exceeded its progress deadline, and "" otherwise.
func deadlineExceeded(workload client.Object) string {
	d, ok := workload.(*appsv1.Deployment)
	if !ok {
		return ""
	}
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == reasonProgressDeadlineExceeded {
			return c.Message
		}
	}
	return ""
}

// podReady reports the pod's Ready condition, which the readiness probes
// decide.
func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// revisionFailure returns why a pod that is not ready failed to start, or ""
// when it is only still starting.
func revisionFailure(pod *corev1.Pod, component string) string {
	for _, cs := range pod.Status.InitContainerStatuses {
		if why := containerFailure(cs); why != "" {
			return why
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == component {
			return containerFailure(cs)
		}
	}
	return ""
}

// startFailures are the waiting reasons of a container that cannot start
// at all.
var startFailures = map[string]bool{
	"ErrImagePull":               true,
	"ImagePullBackOff":           true,
	"InvalidImageName":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
}

// containerFailure returns why a container that is not ready failed: it
// cannot start, or it exited with an error. A container that exited with an
// error and was restarted counts as failed until it becomes ready.
func containerFailure(cs corev1.ContainerStatus) string {
	if cs.Ready {
		return ""
	}
	if w := cs.State.Waiting; w != nil && startFailures[w.Reason] {
		return truncateTo(fmt.Sprintf("the %s container cannot start (%s): %s", cs.Name, w.Reason, w.Message), maxKeaDiagnostic)
	}
	term := cs.State.Terminated
	if term == nil {
		term = cs.LastTerminationState.Terminated
	}
	if term == nil || term.ExitCode == 0 {
		return ""
	}
	why := fmt.Sprintf("the %s container exited with code %d", cs.Name, term.ExitCode)
	if cs.RestartCount > 0 {
		why += fmt.Sprintf(" (%d restarts)", cs.RestartCount)
	}
	if d := keaDiagnostic(term.Message); d != "" {
		why += ": " + d
	}
	return why
}

var (
	// keaLogPrefix matches the timestamp, severity and logger that start a
	// Kea log line, as in
	// "2026-12-06 21:52:26.748 ERROR [kea-dhcp4.dhcp4/1.1405] ".
	keaLogPrefix = regexp.MustCompile(`^\S+ \S+ +(ERROR|FATAL) +\[[^\]]*\] +`)
	// secretValue matches a password, secret or token value, quoted or not,
	// in a key=value or JSON "key": value form.
	secretValue = regexp.MustCompile(`(?i)((?:password|passwd|secret|token)"?\s*[:=]\s*"?)[^\s",;}]+`)
)

// keaDiagnostic picks Kea's reason for exiting from the end of its log (the
// container's termination message): the last ERROR or FATAL line without its
// prefix, or the last line when there is none. Values that look like
// credentials are masked.
func keaDiagnostic(log string) string {
	lines := strings.Split(strings.TrimSpace(log), "\n")
	pick := ""
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if pick == "" {
			pick = line
		}
		if keaLogPrefix.MatchString(line) {
			pick = keaLogPrefix.ReplaceAllString(line, "")
			break
		}
	}
	return truncateTo(secretValue.ReplaceAllString(pick, "${1}*****"), maxKeaDiagnostic)
}

func truncateTo(s string, max int) string {
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// setConfigApplied sets ConfigurationApplied for the generation of the
// resource it describes.
func setConfigApplied(conditions *[]keav1alpha1.ConditionStatus, generation int64, status, reason, message string) {
	setCondition(conditions, keav1alpha1.ConditionTypeConfigApplied, status, reason, message)
	findCondition(*conditions, keav1alpha1.ConditionTypeConfigApplied).ObservedGeneration = generation
}

// markNotApplied records that generation was not rolled out because the
// reconcile stopped before the workload: its configuration is invalid, its
// credentials are missing, or it could not be written.
func markNotApplied(conditions *[]keav1alpha1.ConditionStatus, generation int64, reason, message string) {
	setConfigApplied(conditions, generation, condFalse, reason,
		message+". Pods of an earlier revision may still be serving.")
}

// heldChanges are changes a reconcile kept away from the pods on purpose, to
// preserve memfile leases. The workload then has no newer revision, so its
// rollout state alone would call the configuration applied.
type heldChanges struct {
	// credentials is the rotated credentials revision the pods do not use
	// yet; "" when none (see decideCredentialRollout).
	credentials string
	// unverified reports a held template that cannot be confirmed to carry
	// the current generation (see decideTemplateHold).
	unverified bool
}

// reportHeldChanges corrects a ConfigurationApplied=True that the workload's
// rollout state produced while a change is held back. A rotated credential
// the pods do not use is not applied. A template the operator cannot match
// to the current generation is unknown. A rollout that is progressing or
// failed keeps its own, more specific, report. Ready is not touched: the
// pods keep serving with what they have.
func reportHeldChanges(conditions *[]keav1alpha1.ConditionStatus, generation int64, h heldChanges) {
	c := findCondition(*conditions, keav1alpha1.ConditionTypeConfigApplied)
	if c == nil || c.Status != condTrue {
		return
	}
	switch {
	case h.credentials != "":
		setConfigApplied(conditions, generation, condFalse, reasonCredentialsRolloutPending,
			fmt.Sprintf("A referenced credential Secret changed, and the pods still run with the previous credentials: restarting them would "+
				"discard their memfile leases. The pods keep serving. The new credentials are applied with the next configuration change, "+
				"or now by setting the annotation %s=%s on this resource (see the CredentialsRolloutPending condition).",
				resources.ApproveCredentialRolloutAnnotation, h.credentials))
	case h.unverified:
		setConfigApplied(conditions, generation, condUnknown, reasonGenerationUnverified,
			fmt.Sprintf("The pods keep the pod template of an earlier operator release (see the RestartPending condition), and that release "+
				"did not record reconciling generation %d. The operator cannot tell whether the template includes the latest spec change, "+
				"and does not restart the pods to find out, because that would discard their memfile leases. The next spec change, or the "+
				"annotation %s=%s on this resource, applies the current template.",
				generation, resources.ApproveRestartAnnotation, resources.TemplateRevision))
	}
}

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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/harollout"
	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/kea"
	"github.com/openshift/ocp-kea-dhcp/internal/leasefile"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

// The rolling update of a DHCPv4 HA pair with memfile leases in pod-local
// storage is stepped by the operator through the StatefulSet's
// rolling-update partition; internal/harollout holds the rules. The
// partition and the pod template are written in one update of the
// StatefulSet, and the partition is the only record of how far a rollout
// has gone, so an operator that restarts continues where the StatefulSet is.

const (
	// rolloutRecheck is how soon a rollout that is going on is looked at
	// again. Events of the StatefulSet usually come sooner.
	rolloutRecheck = 5 * time.Second
	// rolloutWaitGrace is how long the next pod may stay uncleared for a
	// reason that normally passes by itself before RolloutBlocked says so.
	// It only delays the report: no pod is ever cleared by time.
	rolloutWaitGrace = 2 * time.Minute

	roleBackup = "backup"
)

// haRollout is the outcome of planHARollout for one reconcile.
type haRollout struct {
	// stepped: the operator steps this workload's rolling updates.
	stepped bool
	plan    harollout.Plan
	// token identifies the pod template; see RolloutTemplateAnnotation.
	token string
}

// activePair returns the ordinals of the two active servers (not backup
// servers) when both run in the StatefulSet, and false otherwise: with one
// active server here its partner is elsewhere, and the operator cannot see
// both sides.
func activePair(ha *keav1alpha1.HAConfig, replicas int32) ([]bool, bool) {
	if ha == nil || replicas < 2 || int(replicas) > len(ha.Peers) {
		return nil, false
	}
	active := make([]bool, replicas)
	n := 0
	for i := range active {
		if ha.Peers[i].Role != roleBackup {
			active[i] = true
			n++
		}
	}
	return active, n == 2
}

// haPeerSettings identifies the HA settings two peers must share to reach
// each other. TLS is part of it although the peers' URLs decide today what
// is spoken: a pair must not find out during a rolling update.
func haPeerSettings(ha *keav1alpha1.HAConfig) string {
	if ha == nil {
		return ""
	}
	type peer struct{ Name, URL, Role string }
	settings := struct {
		Mode         string
		Peers        []peer
		TLSSecret    string
		CertRequired *bool
	}{Mode: ha.Mode}
	for _, p := range ha.Peers {
		settings.Peers = append(settings.Peers, peer{p.Name, p.URL, p.Role})
	}
	if ha.TLS != nil {
		settings.TLSSecret, settings.CertRequired = ha.TLS.SecretRef.Name, ha.TLS.CertRequired
	}
	return shortHash(settings)
}

// replicationOff names the HA setting that keeps a new server from holding
// its partner's leases, or "".
func replicationOff(ha *keav1alpha1.HAConfig) string {
	switch {
	case ha == nil:
		return ""
	case ha.SyncLeases != nil && !*ha.SyncLeases:
		return "sync-leases is false: a server that starts does not fetch its partner's leases"
	case ha.SendLeaseUpdates != nil && !*ha.SendLeaseUpdates:
		return "send-lease-updates is false: a server does not tell its partner about the leases it hands out"
	}
	return ""
}

func shortHash(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		// The values hashed here are plain structs of the API types.
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:10]
}

func statefulSetPartition(sts *appsv1.StatefulSet) int {
	if ru := sts.Spec.UpdateStrategy.RollingUpdate; ru != nil && ru.Partition != nil {
		return int(*ru.Partition)
	}
	return 0
}

// planHARollout decides the rolling-update partition of the StatefulSet
// about to be written and sets it on desired, together with the annotation
// that identifies its pod template. existing is the StatefulSet as stored,
// or nil. When the operator does not step this workload (leases outlive the
// pods, or the pair is not complete in the StatefulSet), desired keeps the
// default strategy and the pods are replaced as soon as each is ready.
// configs are the configurations just rendered for the ordinals, which a pod
// of an earlier operator release is compared with.
func planHARollout(ctx context.Context, c instanceCollector, owner client.Object, ha *keav1alpha1.HAConfig,
	component string, desired *appsv1.StatefulSet, existing client.Object, durable bool, configs [][]byte) (haRollout, error) {
	token := shortHash(desired.Spec.Template)
	mergeOperatorAnnotations(desired, map[string]string{resources.RolloutTemplateAnnotation: token})
	replicas := int32(1)
	if desired.Spec.Replicas != nil {
		replicas = *desired.Spec.Replicas
	}
	active, pair := activePair(ha, replicas)
	if durable || !pair || c.exec == nil {
		return haRollout{token: token}, nil
	}
	out := haRollout{stepped: true, token: token}
	n := int(replicas)
	live, _ := existing.(*appsv1.StatefulSet)
	if live == nil {
		out.plan = harollout.Plan{Partition: n, Phase: harollout.Idle, Reason: harollout.ReasonNoRollout,
			Message: "The StatefulSet is being created"}
	} else {
		in := harollout.Input{
			Pods:           make([]harollout.Pod, n),
			Changing:       live.Annotations[resources.RolloutTemplateAnnotation] != token,
			Observed:       live.Status.ObservedGeneration >= live.Generation,
			Settled:        live.Status.UpdateRevision != "" && live.Status.CurrentRevision == live.Status.UpdateRevision,
			Partition:      statefulSetPartition(live),
			Waived:         owner.GetAnnotations()[resources.ApproveLeaseLossAnnotation] == token,
			PeerSettings:   desired.Spec.Template.Annotations[resources.HAPeerSettingsAnnotation],
			ReplicationOff: replicationOff(ha),
		}
		obs := &keaObserver{ctx: ctx, c: c, component: component, pods: make([]*corev1.Pod, n)}
		for i := range in.Pods {
			in.Pods[i] = harollout.Pod{Name: fmt.Sprintf("%s-%d", live.Name, i), Active: active[i]}
		}
		switch {
		case in.Changing || !in.Observed:
			// Decide does not look at the pods.
		case in.Settled && live.Status.Replicas == replicas && live.Status.UpdatedReplicas == replicas:
			// Every pod exists and runs the one revision there is: nothing
			// to list or ask.
			for i := range in.Pods {
				in.Pods[i].Present, in.Pods[i].AtTarget, in.Pods[i].Baseline = true, true, true
			}
		default:
			pods, err := c.pods(ctx, live, owner.GetName(), component)
			if err != nil {
				return haRollout{}, err
			}
			for _, p := range pods {
				i, ok := podOrdinal(p.pod.Name)
				if !ok || i >= n {
					continue
				}
				rev := p.pod.Labels[appsv1.ControllerRevisionHashLabelKey]
				in.Pods[i].Present = true
				in.Pods[i].AtTarget = rev != "" && rev == live.Status.UpdateRevision
				in.Pods[i].Baseline = rev != "" && rev == live.Status.CurrentRevision
				in.Pods[i].PeerSettings = p.pod.Annotations[resources.HAPeerSettingsAnnotation]
				in.Pods[i].Started = keaContainerStarted(p.pod, component)
				obs.pods[i] = p.pod
				if !hasProbeSocket(p.pod, component) {
					in.Pods[i].Legacy = true
					in.Pods[i].PeerSettings = obs.legacyPeerSettings(i, in.PeerSettings, configs)
				}
			}
		}
		out.plan = harollout.Decide(in, obs)
	}
	partition := int32(out.plan.Partition)
	desired.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition},
	}
	if live != nil && statefulSetPartition(live) != out.plan.Partition {
		logf.FromContext(ctx).Info("moving the rolling-update partition", "statefulset", live.Name,
			"from", statefulSetPartition(live), "to", out.plan.Partition, "reason", out.plan.Reason, "why", out.plan.Message)
	}
	return out, nil
}

func podOrdinal(name string) (int, bool) {
	i := strings.LastIndex(name, "-")
	if i < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(name[i+1:])
	return n, err == nil && n >= 0
}

// keaObserver reads the Kea servers of a StatefulSet's pods for harollout.
type keaObserver struct {
	ctx       context.Context
	c         instanceCollector
	component string
	pods      []*corev1.Pod
	// configs caches what runningConfig read, per ordinal.
	configs map[int]runningConfig
}

type runningConfig struct {
	data []byte
	err  error
}

const (
	// leaseFilesTimeout bounds reading a server's lease files.
	leaseFilesTimeout = 30 * time.Second
	// maxRunningConfig bounds the configuration read from a pod.
	maxRunningConfig = 8 << 20
)

// keaContainerStarted returns when the pod's Kea container last started, or
// the zero time when it is not running.
func keaContainerStarted(pod *corev1.Pod, container string) time.Time {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == container && cs.State.Running != nil {
			return cs.State.Running.StartedAt.Time
		}
	}
	return time.Time{}
}

// read runs a fixed command in the Kea container of the pod at ordinal and
// returns up to max bytes of its output. What keeps it from running is
// reported as a *leasefile.Unavailable: the caller has no evidence then.
func (o *keaObserver) read(ordinal int, command []string, max int) ([]byte, error) {
	pod := o.pods[ordinal]
	if pod == nil {
		return nil, &leasefile.Unavailable{Reason: "the pod does not exist"}
	}
	if running, why := keaContainerRunning(pod, o.component); !running {
		return nil, &leasefile.Unavailable{Reason: why}
	}
	ctx, cancel := context.WithTimeout(o.ctx, leaseFilesTimeout)
	defer cancel()
	var out []byte
	var err error
	if large, ok := o.c.exec.(largeOutputExecutor); ok {
		out, err = large.ExecUpTo(ctx, pod.Namespace, pod.Name, o.component, command, max)
	} else {
		out, err = o.c.exec.Exec(ctx, pod.Namespace, pod.Name, o.component, command)
	}
	switch {
	case err != nil && isForbidden(err):
		return nil, &leasefile.Unavailable{Reason: "the operator is not allowed to exec into the pod; see RBAC in docs/health.md", Settled: true}
	case err != nil:
		return nil, &leasefile.Unavailable{Reason: truncate(err.Error())}
	}
	return out, nil
}

// runningConfig returns the configuration the Kea server at ordinal was
// started with: the file in the pod, which the pod's init container wrote
// once and Kea reads. Nothing of it is logged or reported; it can hold
// credentials.
func (o *keaObserver) runningConfig(ordinal int) ([]byte, error) {
	if c, ok := o.configs[ordinal]; ok {
		return c.data, c.err
	}
	data, err := o.read(ordinal, []string{"cat", resources.ConfigMountPath + "/" + resources.ConfigFileName(o.component)}, maxRunningConfig)
	if err == nil && len(data) >= maxRunningConfig {
		data, err = nil, &leasefile.Unavailable{Reason: fmt.Sprintf("the configuration in the pod is larger than %d bytes", maxRunningConfig)}
	}
	if o.configs == nil {
		o.configs = map[int]runningConfig{}
	}
	o.configs[ordinal] = runningConfig{data: data, err: err}
	return data, err
}

// legacyPeerSettings stands in for the peer settings annotation of a pod
// rendered before the operator recorded it. It returns target, the
// annotation of the pod template to roll out, when the configuration the pod
// runs with needs the same of its HA partner as the configuration about to
// be rolled out; another value when it needs something else; and "" when
// that cannot be told.
func (o *keaObserver) legacyPeerSettings(ordinal int, target string, configs [][]byte) string {
	if target == "" || len(configs) == 0 {
		return ""
	}
	running, err := o.runningConfig(ordinal)
	if err != nil {
		return ""
	}
	have, err := kea.HAWireSettings(running)
	if err != nil {
		return ""
	}
	// Every ordinal's configuration lists the same peers.
	want, err := kea.HAWireSettings(configs[0])
	if err != nil {
		return ""
	}
	if have == want {
		return target
	}
	return "running-config:" + have
}

// LeaseFiles reads the lease files of the server at ordinal, at the path its
// own configuration gives.
func (o *keaObserver) LeaseFiles(ordinal int) (*leasefile.Snapshot, error) {
	config, err := o.runningConfig(ordinal)
	if err != nil {
		return nil, err
	}
	return leasefile.Read(config, func(command []string, max int) ([]byte, error) { return o.read(ordinal, command, max) })
}

func (o *keaObserver) Observe(ordinal int) harollout.Observation {
	pod := o.pods[ordinal]
	if pod == nil {
		return harollout.Observation{NotRunning: "the pod does not exist"}
	}
	if running, why := keaContainerRunning(pod, o.component); !running {
		return harollout.Observation{NotRunning: why}
	}
	if !hasProbeSocket(pod, o.component) {
		// Kea runs and serves, but there is nothing to ask it through.
		return harollout.Observation{Err: "its pod template is from an operator release before template revision 6 " +
			"and has no probe control socket; see \"Upgrading the operator with memfile leases\" in docs/ha.md"}
	}
	s, noAnswer, err := o.c.keaStatus(o.ctx, pod, o.component)
	switch {
	case noAnswer:
		return harollout.Observation{NoAnswer: true}
	case err != nil && isForbidden(err):
		return harollout.Observation{Err: "the operator is not allowed to exec into the pod; see RBAC in docs/health.md"}
	case err != nil:
		return harollout.Observation{Err: truncate(err.Error())}
	}
	return harollout.Observation{Status: s}
}

// hasProbeSocket reports whether the pod was rendered with the probe control
// socket the operator asks Kea through: template revision 6 added it together
// with the probes that use it.
func hasProbeSocket(pod *corev1.Pod, component string) bool {
	for _, c := range pod.Spec.Containers {
		if c.Name == component {
			return c.ReadinessProbe != nil
		}
	}
	return false
}

func (o *keaObserver) Leases(ordinal int) (int, error) {
	pod := o.pods[ordinal]
	if pod == nil {
		return 0, errors.New("the pod does not exist")
	}
	ctx, cancel := context.WithTimeout(o.ctx, execTimeout)
	defer cancel()
	out, err := o.c.exec.Exec(ctx, pod.Namespace, pod.Name, o.component, health.LeaseCountCommand())
	if err != nil {
		// The script says on standard error why it could not count, and the
		// executor adds that to the error.
		return 0, errors.New(truncate(err.Error()))
	}
	return health.ParseLeaseCount(out)
}

// rolloutWait remembers since when a rollout has been waiting.
type rolloutWait struct {
	since time.Time
}

// rolloutWaits tracks, per server, since when its rollout has been waiting
// for something that normally passes by itself. It is kept in memory: an
// operator that restarts reports a rollout that stays stuck as blocked one
// grace period later, and decides the partition exactly as before.
type rolloutWaits struct {
	mu    sync.Mutex
	now   func() time.Time
	since map[client.ObjectKey]rolloutWait
}

// overdue records that the rollout of key is waiting (or no longer is) and
// reports whether it has been for longer than the grace period.
func (w *rolloutWaits) overdue(key client.ObjectKey, waiting bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now
	if w.now != nil {
		now = w.now
	}
	if !waiting {
		delete(w.since, key)
		return false
	}
	if w.since == nil {
		w.since = map[client.ObjectKey]rolloutWait{}
	}
	first, ok := w.since[key]
	if !ok {
		first = rolloutWait{since: now()}
		w.since[key] = first
	}
	return now().Sub(first.since) > rolloutWaitGrace
}

// reportHARollout sets RolloutBlocked from the plan, announces a newly
// blocked rollout once with a Warning event, and returns how soon to look
// again.
func reportHARollout(conditions *[]keav1alpha1.ConditionStatus, recorder record.EventRecorder, owner runtime.Object,
	r haRollout, overdue bool) time.Duration {
	if !r.stepped {
		removeCondition(conditions, keav1alpha1.ConditionTypeRolloutBlocked)
		return 0
	}
	p := r.plan
	blocked := p.Phase == harollout.Blocked || (p.Phase == harollout.Waiting && overdue)
	if !blocked {
		setCondition(conditions, keav1alpha1.ConditionTypeRolloutBlocked, condFalse, p.Reason, p.Message)
		switch p.Phase {
		case harollout.Idle:
			return 0
		case harollout.Waived:
			return statusPollInterval
		}
		return rolloutRecheck
	}
	msg := p.Message + fmt.Sprintf(". The pods not yet replaced keep serving with their leases. The rollout continues by itself "+
		"once the pair is synchronized, or when the resource is corrected. To replace the remaining pods regardless, set the "+
		"annotation %s=%s on this resource: leases that only those pods hold are then lost unless you export them first "+
		"(see docs/ha.md).", resources.ApproveLeaseLossAnnotation, r.token)
	prev := findCondition(*conditions, keav1alpha1.ConditionTypeRolloutBlocked)
	announced := prev != nil && prev.Status == condTrue && prev.Reason == p.Reason
	setCondition(conditions, keav1alpha1.ConditionTypeRolloutBlocked, condTrue, p.Reason, msg)
	if !announced && recorder != nil {
		recorder.Event(owner, corev1.EventTypeWarning, p.Reason, truncate("The rolling update is blocked: "+p.Message))
	}
	return statusPollInterval
}

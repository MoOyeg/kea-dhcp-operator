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

// Package harollout decides how far the rolling update of an HA pair of
// DHCPv4 servers may go.
//
// The two active servers of a pair that keeps memfile leases in pod-local
// storage are each other's only copy of the leases. A StatefulSet replaces
// its pods from the highest ordinal down and goes on as soon as the new pod
// is ready, which says nothing about what the new pod holds. The operator
// therefore keeps the StatefulSet's rolling-update partition above every pod
// it has not cleared, and lowers it one ordinal at a time. A pod is cleared
// for replacement only on evidence that the pod left behind holds the
// leases: what both Kea servers report about themselves and each other, and
// the number of leases each holds. Neither a pod's readiness nor the passing
// of time ever clears one.
//
// A pod rendered before template revision 6 has no control socket the
// operator can ask. The one rolling update that replaces such pods (the
// first after an upgrade of the operator) is cleared on what the servers'
// lease files record instead, lease by lease; see clearLegacy.
//
// Decide is a pure function of what the StatefulSet, its pods and the Kea
// servers say now. The partition it returns is stored in the StatefulSet, so
// an operator that restarts continues from the same step.
package harollout

import (
	"errors"
	"fmt"
	"time"

	"github.com/openshift/ocp-kea-dhcp/internal/health"
	"github.com/openshift/ocp-kea-dhcp/internal/leasefile"
)

// Phase says what a rolling update is doing.
type Phase string

const (
	// Idle: every pod runs the pod template and nothing is rolling out.
	Idle Phase = "Idle"
	// Progressing: the rollout goes on by itself.
	Progressing Phase = "Progressing"
	// Waiting: the next pod is not cleared yet, for a reason that normally
	// passes by itself (a server still joining its partner). The caller
	// reports it as blocked when it lasts.
	Waiting Phase = "Waiting"
	// Blocked: the next pod is not cleared and nothing the servers do by
	// themselves will change that.
	Blocked Phase = "Blocked"
	// Waived: the user gave up the protection for this rollout.
	Waived Phase = "Waived"
)

// Reasons of a Plan.
const (
	ReasonNoRollout                = "NoRolloutPending"
	ReasonInProgress               = "RolloutInProgress"
	ReasonWaived                   = "LeaseProtectionWaived"
	ReasonPeerSettingsChanged      = "PeerSettingsChanged"
	ReasonReplicationDisabled      = "LeaseReplicationDisabled"
	ReasonLeaseHolderNotConfirmed  = "LeaseHolderNotConfirmed"
	ReasonReplacementNotJoined     = "ReplacementNotJoined"
	ReasonReplacementIsolated      = "ReplacementIsolated"
	ReasonReplacementMissingLeases = "ReplacementMissingLeases"
)

// Pod is one ordinal of the StatefulSet.
type Pod struct {
	Name string
	// Present: the pod exists and is not being deleted.
	Present bool
	// AtTarget: the pod runs the StatefulSet's update revision.
	AtTarget bool
	// Baseline: the pod runs the StatefulSet's current revision, the one all
	// pods ran when the last rollout completed. Such a pod has not been
	// replaced by a rollout that is still going on.
	Baseline bool
	// Active: the server is one of the pair's two active servers (primary,
	// secondary or standby), not a backup server.
	Active bool
	// PeerSettings identifies the HA settings the pod was started with that
	// its partner must share to talk to it; "" when not recorded.
	PeerSettings string
	// Legacy: the pod was rendered before template revision 6. Its Kea
	// server has no control socket the operator can ask; only its lease
	// files say what it holds.
	Legacy bool
	// Started is when the pod's Kea container last started; zero when it is
	// not running.
	Started time.Time
}

// Observation is what the operator found out about one Kea server.
type Observation struct {
	// NotRunning says why the Kea container is not running; "" when it runs.
	NotRunning string
	// NoAnswer: the status command ran in the pod and Kea gave no answer.
	NoAnswer bool
	// Status is Kea's answer to status-get, nil when there is none.
	Status *health.Status
	// Err says why there is no answer, when it is not one of the above: the
	// operator does not know the server's state.
	Err string
}

// Observer reads the servers. Decide only calls it when a pod is waiting to
// be cleared, so a pair at rest costs nothing.
type Observer interface {
	// Observe returns the state of the server at ordinal.
	Observe(ordinal int) Observation
	// Leases returns how many leases the server at ordinal holds.
	Leases(ordinal int) (int, error)
	// LeaseFiles returns what the lease files of the server at ordinal
	// record. An error that is a *leasefile.Unavailable says why they are no
	// evidence.
	LeaseFiles(ordinal int) (*leasefile.Snapshot, error)
}

// Input is the state of the StatefulSet.
type Input struct {
	// Pods, by ordinal. Exactly two are Active.
	Pods []Pod
	// Changing: the pod template about to be written differs from the one
	// the StatefulSet has, so its status and its pods' revisions describe
	// the previous template.
	Changing bool
	// Observed: the StatefulSet controller has seen the current spec, so the
	// revisions in the status are those of the current pod template.
	Observed bool
	// Settled: the StatefulSet's current revision is its update revision.
	Settled bool
	// Partition is the StatefulSet's rolling-update partition as stored.
	Partition int
	// Waived: the user approved this rollout without lease protection.
	Waived bool
	// PeerSettings is Pod.PeerSettings of the pod template to roll out.
	PeerSettings string
	// ReplicationOff names the setting of the pod template to roll out that
	// keeps a new server from holding its partner's leases; "" when none.
	ReplicationOff string
}

// Plan is the outcome of Decide.
type Plan struct {
	// Partition is the rolling-update partition to store: pods at this
	// ordinal and above may be replaced.
	Partition int
	Phase     Phase
	Reason    string
	// Message says what the rollout is doing or what keeps it from going on.
	Message string
}

// Decide returns the partition for the StatefulSet and why.
func Decide(in Input, obs Observer) Plan {
	n := len(in.Pods)
	closed := func(phase Phase, reason, msg string) Plan {
		return Plan{Partition: n, Phase: phase, Reason: reason, Message: msg}
	}
	if in.Changing {
		// Nothing known about the pods applies to the new template yet. The
		// StatefulSet controller acts on a template the moment it is stored,
		// on every pod from the partition up, so the template is stored with
		// every pod behind the partition and the pods are cleared one by one
		// once the controller reports against it.
		return closed(Progressing, ReasonInProgress, "A new pod template was stored; no pod is replaced before the pair has been checked")
	}
	if !in.Observed {
		return Plan{Partition: min(max(in.Partition, 0), n), Phase: Progressing, Reason: ReasonInProgress,
			Message: "Waiting for the StatefulSet controller to pick up the pod template"}
	}
	candidate := -1
	for i, p := range in.Pods {
		if !p.Present {
			return Plan{Partition: min(max(in.Partition, 0), n), Phase: Progressing, Reason: ReasonInProgress,
				Message: fmt.Sprintf("Waiting for pod %s to be created", podName(p, i))}
		}
		if !p.AtTarget {
			candidate = i
		}
	}
	if candidate < 0 {
		if in.Settled {
			return closed(Idle, ReasonNoRollout, "Every pod runs the current pod template")
		}
		// A pod below the partition is created from the current revision,
		// which is still the previous template until all pods are ready.
		return Plan{Partition: 0, Phase: Progressing, Reason: ReasonInProgress,
			Message: "Every pod runs the new pod template; waiting for all of them to be ready"}
	}
	if in.Waived {
		return Plan{Partition: 0, Phase: Waived, Reason: ReasonWaived,
			Message: "This rollout was approved without lease protection: the pods are replaced as soon as each new one is ready"}
	}

	c := in.Pods[candidate]
	if !c.Active {
		return Plan{Partition: candidate, Phase: Progressing, Reason: ReasonInProgress,
			Message: fmt.Sprintf("Replacing backup server %s, which no client depends on", c.Name)}
	}
	partner := -1
	for i, p := range in.Pods {
		if p.Active && i != candidate {
			partner = i
		}
	}
	if partner < 0 {
		return Plan{Partition: candidate, Phase: Progressing, Reason: ReasonInProgress,
			Message: fmt.Sprintf("Replacing %s, whose partner is not in this StatefulSet", c.Name)}
	}
	ok, phase, reason, msg := clear(in, obs, candidate, partner)
	if ok {
		return Plan{Partition: candidate, Phase: Progressing, Reason: ReasonInProgress, Message: msg}
	}
	// candidate+1 keeps every pod already replaced at or above the
	// partition, so one that is recreated comes back from the new template.
	return Plan{Partition: candidate + 1, Phase: phase, Reason: reason, Message: msg}
}

func podName(p Pod, ordinal int) string {
	if p.Name != "" {
		return p.Name
	}
	return fmt.Sprintf("with ordinal %d", ordinal)
}

// server is one Kea server as the pair's rules see it.
type server struct {
	pod Pod
	obs Observation
	ha  *health.HAStatus
	// state is the server's HA state, "" when unknown.
	state string
}

func observe(in Input, obs Observer, ordinal int) server {
	s := server{pod: in.Pods[ordinal], obs: obs.Observe(ordinal)}
	if st := s.obs.Status; st != nil && len(st.Args.HA) > 0 {
		s.ha = &st.Args.HA[0]
		s.state = s.ha.Servers.Local.State
	}
	return s
}

// answering reports whether Kea answered with its HA state, its DHCP sockets
// open and its service not disabled by a lost database or a command.
func (s server) answering() bool {
	return s.state != "" && health.Assess(s.obs.Status, true, false).Ready
}

// serving reports whether the server answers clients: together with its
// partner, or without it.
func (s server) serving() bool {
	return s.answering() && (s.state == s.ha.Mode || s.state == health.HAStatePartnerDown || s.state == haStateCommunicationRecovery)
}

// inStep reports whether the server serves in the pair's normal state and
// is in touch with a partner it sees in that state too. Kea names the normal
// state after the mode: load-balancing or hot-standby.
func (s server) inStep() bool {
	if !s.answering() || s.state != s.ha.Mode {
		return false
	}
	r := s.ha.Servers.Remote
	return r != nil && r.InTouch && !r.CommunicationInterrupted && r.LastState == s.ha.Mode
}

// alone reports whether the server answers clients without its partner: it
// gave up on it (partner-down), or serves in another state and says that it
// has lost communication. A partner view that is merely a heartbeat old (the
// partner seen in waiting or ready while it already serves) is not that.
func (s server) alone() bool {
	if !s.serving() {
		return false
	}
	r := s.ha.Servers.Remote
	return s.state == health.HAStatePartnerDown || (r != nil && r.CommunicationInterrupted)
}

// silent reports whether the server is known not to answer clients: Kea is
// not running, does not answer, or is still joining its partner. A server
// whose state the operator could not read is not silent.
func (s server) silent() bool {
	return s.obs.NotRunning != "" || s.obs.NoAnswer || health.HAJoining(s.state)
}

// describe says what is known about the server.
func (s server) describe() string {
	switch {
	case s.obs.NotRunning != "":
		return "is not running (" + s.obs.NotRunning + ")"
	case s.obs.NoAnswer:
		return "does not answer status-get"
	case s.obs.Status == nil:
		return "could not be asked for its HA state (" + s.obs.Err + ")"
	case s.state == "":
		return "reports no HA state"
	}
	if a := health.Assess(s.obs.Status, true, false); !a.Ready {
		return "does not serve (" + a.Message + ")"
	}
	out := "is in HA state " + s.state
	if r := s.ha.Servers.Remote; r != nil {
		switch {
		case !r.InTouch:
			out += " and has not heard from its partner"
		case r.CommunicationInterrupted:
			out += " and has lost communication with its partner"
		default:
			out += " and sees its partner in state " + r.LastState
		}
	}
	return out
}

// clear reports whether the pod at candidate may be replaced: whether the
// pod at partner demonstrably holds the leases the candidate holds.
func clear(in Input, obs Observer, candidate, partner int) (ok bool, phase Phase, reason, msg string) {
	// What the settings themselves rule out, before any pod is touched.
	if in.ReplicationOff != "" {
		return false, Blocked, ReasonReplicationDisabled, fmt.Sprintf(
			"The HA settings turn lease replication off (%s), so a new pod never holds the leases of its partner "+
				"and a rolling update cannot keep them", in.ReplicationOff)
	}
	p := in.Pods[partner]
	c := in.Pods[candidate]
	if p.PeerSettings != "" && in.PeerSettings != "" && p.PeerSettings != in.PeerSettings {
		return false, Blocked, ReasonPeerSettingsChanged, fmt.Sprintf(
			"The new pod template changes how the HA peers reach each other (mode, peer names, roles, URLs or TLS). "+
				"The pod replacing %s could not synchronize with %s, which still runs the previous settings: it would serve "+
				"without its partner's leases, and the leases would be lost with the second pod", c.Name, p.Name)
	}

	if c.Legacy || p.Legacy {
		return clearLegacy(in, obs, candidate, partner)
	}

	cs, ps := observe(in, obs, candidate), observe(in, obs, partner)

	// The two serve together and each sees the other doing so: they hold
	// the same leases if the partner holds as many as the candidate. The
	// count catches a server that reached the normal state without fetching
	// its partner's leases, which Kea allows in more than one way.
	if cs.inStep() && ps.inStep() {
		have, err := obs.Leases(candidate)
		if err != nil {
			return false, Waiting, holderReason(p), fmt.Sprintf("The leases of %s could not be counted: %v", c.Name, err)
		}
		kept, err := obs.Leases(partner)
		if err != nil {
			return false, Waiting, holderReason(p), fmt.Sprintf("The leases of %s could not be counted: %v", p.Name, err)
		}
		if kept >= have {
			return true, Progressing, ReasonInProgress, fmt.Sprintf(
				"Replacing %s: %s serves in HA state %s with it and holds %d leases, as many as %s holds (%d)",
				c.Name, p.Name, ps.state, kept, c.Name, have)
		}
		if !p.Baseline {
			return false, Waiting, ReasonReplacementMissingLeases, fmt.Sprintf(
				"%s serves in HA state %s with its partner but holds %d leases while %s holds %d: it has not fetched "+
					"its partner's leases. Delete pod %s so that it synchronizes when it starts again",
				p.Name, ps.state, kept, c.Name, have, p.Name)
		}
		return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
			"%s, which would be left holding the leases, holds %d while %s holds %d", p.Name, kept, c.Name, have)
	}

	// The partner has not been replaced since the last completed rollout and
	// serves, and the candidate holds nothing the partner lacks: Kea is not
	// serving in it, or it is itself the replacement of a rollout that never
	// completed, and what it holds it fetched from the partner or handed out
	// while cut off from it.
	if p.Baseline && ps.serving() {
		switch {
		case cs.silent():
			return true, Progressing, ReasonInProgress, fmt.Sprintf(
				"Replacing %s, which %s: %s serves in HA state %s", c.Name, cs.describe(), p.Name, ps.state)
		case !c.Baseline:
			return true, Progressing, ReasonInProgress, fmt.Sprintf(
				"Replacing %s again, which never finished joining its partner: %s serves in HA state %s",
				c.Name, p.Name, ps.state)
		}
	}

	if !p.Baseline {
		// The partner is this rollout's replacement and has not joined. One
		// that serves alone while the lease holder serves too is the case to
		// say at once: it hands out addresses from an empty lease database.
		if ps.alone() && cs.serving() {
			return false, Blocked, ReasonReplacementIsolated, fmt.Sprintf(
				"%s, the replacement, %s; %s %s. The two servers do not reach each other. %s started with an empty lease "+
					"database, so clients it answers can be given addresses that %s has leased to others",
				p.Name, ps.describe(), c.Name, cs.describe(), p.Name, c.Name)
		}
		return false, Waiting, ReasonReplacementNotJoined, fmt.Sprintf(
			"%s, the replacement, %s; %s, which holds the leases, %s", p.Name, ps.describe(), c.Name, cs.describe())
	}
	return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
		"%s, which would be left holding the leases, %s; %s %s. Nothing shows that they hold the same leases",
		p.Name, ps.describe(), c.Name, cs.describe())
}

func holderReason(partner Pod) string {
	if partner.Baseline {
		return ReasonLeaseHolderNotConfirmed
	}
	return ReasonReplacementNotJoined
}

// haStateCommunicationRecovery is the state of a load-balancing server that
// has lost its partner and not yet given it up.
const haStateCommunicationRecovery = "communication-recovery"

// Limits of what lease files are taken as evidence for.
const (
	// WitnessAge is how recently a client must have obtained or renewed a
	// lease that both servers of a legacy pair record and neither has let
	// expire, for the files to show that the server left behind still takes
	// part in the pair. It is not a timeout: a pair without such a lease
	// waits for one.
	WitnessAge = 10 * time.Minute
	// maxClockSkew is the difference between the two servers' clocks at
	// which Kea stops HA lease replication for good (the terminated state).
	// Dates in the two servers' lease files may be that far apart.
	maxClockSkew = 60
)

const legacyWhy = "runs a pod template from before template revision 6 and cannot be asked for its HA state"

// clearLegacy decides for a pair with a pod rendered before template
// revision 6, which the operator cannot ask anything. That is the rolling
// update after an upgrade of the operator, and it has two steps.
//
// First both pods are legacy. Neither says what state it is in, so the pod
// left behind is cleared as lease holder only when the lease files show all
// of the following: it records every lease the other holds, client for
// client, with an expiry at least as late and not yet reached by its own
// clock; the newest lease that both record identically and that neither has
// let expire was obtained within WitnessAge, not after the pods' clocks, and
// more than the clock skew Kea allows after its Kea process started, so that
// process took part in the pair that recently; and the two clocks are not
// so far apart that Kea has stopped replicating.
//
// Then the remaining legacy pod is replaced, and the pod left behind is the
// first step's replacement, which answers: it must serve in the pair's
// normal state in touch with a partner it sees in that state, and its lease
// file must record every lease in the legacy pod's, none of them expired by
// its own clock. The clocks must be no further apart here either.
//
// A lease of the pod that leaves counts until both clocks say it is over.
//
// Leases are compared record by record here and only here. A pair whose
// pods can both be asked is cleared on their lease counts, as before.
//
// Whatever the files do not show keeps the pod where it is. There is no
// rule here for replacing a replacement again, or for a pod that is down:
// with a partner that cannot be asked, those need the user's approval.
func clearLegacy(in Input, obs Observer, candidate, partner int) (ok bool, phase Phase, reason, msg string) {
	c, p := in.Pods[candidate], in.Pods[partner]
	if !c.Legacy {
		return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
			"%s, which would be left holding the leases, %s. %s, which this rollout already replaced once, is not replaced "+
				"again on that basis", p.Name, legacyWhy, c.Name)
	}

	var ps server
	if p.Legacy {
		if p.PeerSettings == "" {
			return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
				"%s %s, and the HA settings it runs with could not be read from its configuration: nothing shows that a new "+
					"pod could synchronize with it", p.Name, legacyWhy)
		}
		if p.Started.IsZero() {
			return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
				"Kea is not running in %s, which would be left holding the leases", p.Name)
		}
	} else {
		ps = observe(in, obs, partner)
		if !ps.inStep() {
			if !p.Baseline && ps.alone() && !c.Started.IsZero() {
				return false, Blocked, ReasonReplacementIsolated, fmt.Sprintf(
					"%s, the replacement, %s; %s, which holds the leases, is running. The two servers do not reach each other. "+
						"%s started with an empty lease database, so clients it answers can be given addresses that %s has "+
						"leased to others", p.Name, ps.describe(), c.Name, p.Name, c.Name)
			}
			return false, Waiting, holderReason(p), fmt.Sprintf(
				"%s, which would be left holding the leases, %s; %s %s", p.Name, ps.describe(), c.Name, legacyWhy)
		}
	}

	// The pod that leaves is read first: a lease renewed between the two
	// readings then shows later in the pod that stays, never earlier.
	leaving, why, settled := leaseFiles(obs, candidate, c)
	if leaving == nil {
		return false, unavailablePhase(settled), ReasonLeaseHolderNotConfirmed, why
	}
	staying, why, settled := leaseFiles(obs, partner, p)
	if staying == nil {
		return false, unavailablePhase(settled), ReasonLeaseHolderNotConfirmed, why
	}
	// Kea stops replicating between partners whose clocks are this far
	// apart, and everything below compares what one clock wrote with what
	// the other says.
	if skew := leaving.Now - staying.Now; skew > maxClockSkew || skew < -maxClockSkew {
		return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
			"The clocks of %s and %s differ by %d seconds. Kea stops replicating leases between HA partners whose clocks are "+
				"more than %d seconds apart, and does not start again until both are restarted", c.Name, p.Name, abs(skew), maxClockSkew)
	}
	missing, expired, kept := leaving.MissingFrom(staying)
	if len(missing) > 0 {
		reason, hint := ReasonLeaseHolderNotConfirmed, ""
		switch {
		case expired == len(missing):
			// The records are there. The clock of the pod that stays is ahead,
			// and by it the leases are over: it may give the addresses away
			// while the clients still hold them.
			hint = fmt.Sprintf(": %s records them, but by its own clock they have expired, while by the clock of %s the clients "+
				"still hold them. The rollout goes on when they have expired there too or the clients have renewed them",
				p.Name, c.Name)
		case !p.Legacy && !p.Baseline:
			reason = ReasonReplacementMissingLeases
			hint = fmt.Sprintf(". It has not fetched its partner's leases. Delete pod %s so that it synchronizes when it starts again", p.Name)
		}
		return false, Waiting, reason, fmt.Sprintf(
			"The lease file of %s, which would be left holding the leases, has no matching record for %d of the %d leases in "+
				"the lease file of %s (for example %s)%s", p.Name, len(missing), kept, c.Name, missing[0], hint)
	}
	if !p.Legacy {
		return true, Progressing, ReasonInProgress, fmt.Sprintf(
			"Replacing %s, which %s: %s serves in HA state %s with it, and its lease file records all %d leases in the lease file of %s",
			c.Name, legacyWhy, p.Name, ps.state, kept, c.Name)
	}

	const next = "Neither pod can be asked for its HA state, so only a lease that both recorded shows that %s still takes part " +
		"in the pair. The rollout goes on when a client next obtains or renews a lease"
	witness, shared := leaving.NewestShared(staying)
	// Whichever server served the client dated the lease by its own clock,
	// which was read after the lease was. A lease dated after both clocks
	// was written before a clock was set back, and then no date in the
	// files says how long ago anything happened. The age of the lease is
	// taken from the later clock, which makes it no younger than it is.
	latest := max(leaving.Now, staying.Now)
	obtained := witness.CLTT()
	switch age := time.Duration(latest-obtained) * time.Second; {
	case !shared:
		return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
			"The lease files of %s and %s record no unexpired lease in common. "+next, c.Name, p.Name, p.Name)
	case obtained > latest:
		return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
			"The newest lease that the lease files of %s and %s both record (%s) is dated %s after the clocks of both pods. A clock "+
				"was set back since it was written, so the files do not show how recently %s took part in the pair. The rollout "+
				"waits until the clocks have passed that time",
			c.Name, p.Name, witness.Address, time.Duration(obtained-latest)*time.Second, p.Name)
	case obtained <= p.Started.Unix()+maxClockSkew:
		// The lease may be dated by the other pod's clock, which may be
		// ahead by as much as Kea allows: a lease dated less than that after
		// the start may have been obtained before it.
		return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
			"The lease files of %s and %s agree on %d leases, but the newest lease both record was not obtained more than %d "+
				"seconds after Kea in %s last started, which is how far the pods' clocks may differ. "+next,
			c.Name, p.Name, kept, maxClockSkew, p.Name, p.Name)
	case age > WitnessAge:
		return false, Waiting, ReasonLeaseHolderNotConfirmed, fmt.Sprintf(
			"The lease files of %s and %s agree on %d leases, but the newest lease both record was obtained %s ago, more than %s. "+next,
			c.Name, p.Name, kept, age, WitnessAge, p.Name)
	default:
		return true, Progressing, ReasonInProgress, fmt.Sprintf(
			"Replacing %s, which %s: the lease file of %s records all %d leases in the lease file of %s, the newest of them "+
				"obtained %s ago", c.Name, legacyWhy, p.Name, kept, c.Name, age)
	}
}

// leaseFiles reads the lease files of a pod, or says why they are no
// evidence and whether that is settled.
func leaseFiles(obs Observer, ordinal int, pod Pod) (s *leasefile.Snapshot, why string, settled bool) {
	s, err := obs.LeaseFiles(ordinal)
	if err == nil && s != nil {
		return s, "", false
	}
	var u *leasefile.Unavailable
	switch {
	case err == nil:
		err = errors.New("they could not be read")
	case errors.As(err, &u):
		settled = u.Settled
	}
	return nil, fmt.Sprintf("The lease files of %s show nothing: %v. Without them nothing shows which leases a pod from before "+
		"template revision 6 holds", pod.Name, err), settled
}

func unavailablePhase(settled bool) Phase {
	if settled {
		return Blocked
	}
	return Waiting
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

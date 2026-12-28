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

package resources

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/openshift/ocp-kea-dhcp/internal/health"
)

// Probe timing. Every probe runs one status-get, bounded by wget -T, inside
// TimeoutSeconds.
const (
	readinessTimeoutSeconds = health.RequestTimeoutSeconds + 1
	// Startup and liveness wait longer for an answer; see
	// health.LivenessTimeoutSeconds. It stays under the liveness period.
	livenessTimeoutSeconds = health.LivenessTimeoutSeconds + 1

	// Startup: up to 5 minutes for Kea to load its configuration and open
	// its control socket (it connects to a lease database first).
	startupPeriodSeconds    = 5
	startupFailureThreshold = 60

	// Liveness: Kea has not answered status-get for about a minute. Nothing
	// outside the process (database, DHCP sockets, HA peer) is checked, so
	// an outage elsewhere does not restart the container as long as Kea
	// still answers within the probe timeout.
	livenessPeriodSeconds    = 15
	livenessFailureThreshold = 4

	// Readiness: see health.ReadinessCommand.
	readinessPeriodSeconds    = 10
	readinessFailureThreshold = 3
)

// withKeaProbes adds the startup, liveness and readiness probes to the Kea
// container of a component that has a probe control socket (all but the
// deprecated Control Agent).
//
// It also makes the end of Kea's log the container's termination message
// when Kea exits with an error. Kea logs to standard output by default and
// names the reason it rejected a configuration in its last lines; the
// operator quotes it in the ConfigurationApplied condition without needing
// to read pod logs.
func withKeaProbes(c *corev1.Container, component string) {
	port := health.Port(component)
	if port == 0 {
		return
	}
	c.TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	exec := func(cmd []string, timeout, period, failures int32) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler:     corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: cmd}},
			TimeoutSeconds:   timeout,
			PeriodSeconds:    period,
			SuccessThreshold: 1,
			FailureThreshold: failures,
		}
	}
	c.StartupProbe = exec(health.LivenessCommand(port), livenessTimeoutSeconds, startupPeriodSeconds, startupFailureThreshold)
	c.LivenessProbe = exec(health.LivenessCommand(port), livenessTimeoutSeconds, livenessPeriodSeconds, livenessFailureThreshold)
	c.ReadinessProbe = exec(health.ReadinessCommand(component), readinessTimeoutSeconds, readinessPeriodSeconds, readinessFailureThreshold)
}

const checkUDP6Annotation = "kea.openshift.io/check-udp6-listener"

// Linux reports UDP port 547 as 0223 and an unconnected socket as state 07.
// Run only after the normal status-get checks, in a private network namespace.
const udp6ListenerCheck = `
while read -r slot local_addr remote_addr state rest; do
  case "$local_addr/$state" in *:0223/07) exit 0;; esac
done < /proc/net/udp6
echo '` + health.ReasonSocketsNotReady + `: no UDP6 listener on port 547'
exit 1`

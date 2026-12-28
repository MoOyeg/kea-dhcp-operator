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
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/openshift/ocp-kea-dhcp/internal/health"
)

// Probe timing. Every probe runs one status-get, bounded by wget -T or nc -w, inside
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
	// ISC 3.2.1 installs these executables with mode 0754. With DAC_OVERRIDE
	// dropped, even uid 0 needs the executable group. Leave custom images alone.
	ref, _, _ := strings.Cut(c.Image, "@")
	binary := strings.TrimPrefix(DefaultCommandForComponent(component), "/usr/sbin/")
	if c.SecurityContext != nil && c.SecurityContext.RunAsGroup == nil && ref == "docker.cloudsmith.io/isc/docker/"+binary+":3.2.1" {
		gid := int64(101)
		c.SecurityContext.RunAsGroup = &gid
	}
	live, ready := health.LivenessCommand(port), health.ReadinessCommand(component)
	if health.Kea32OrLater(c.Image) {
		c.Command = withShellPrefix(c.Command, health.InitAuth)
		live, ready = health.AuthLiveness(port), health.AuthReadiness(component)
	}
	c.StartupProbe = exec(live, livenessTimeoutSeconds, startupPeriodSeconds, startupFailureThreshold)
	c.LivenessProbe = exec(live, livenessTimeoutSeconds, livenessPeriodSeconds, livenessFailureThreshold)
	c.ReadinessProbe = exec(ready, readinessTimeoutSeconds, readinessPeriodSeconds, readinessFailureThreshold)
}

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
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	keav1alpha1 "github.com/openshift/ocp-kea-dhcp/api/v1alpha1"
	"github.com/openshift/ocp-kea-dhcp/internal/resources"
)

const testListenAny4 = "0.0.0.0"

// haWiring is what the operator wired for an HA server: the ports in the
// rendered peer URLs (Kea binds this server's URL; peers dial the others),
// the HA Services, the control Service, and the probe ports.
type haWiring struct {
	urlPorts             map[int32]bool
	headless, control    corev1.ServicePort
	hasControl           bool
	perPod               []corev1.ServicePort
	probePorts           []int32
	renderedListenerPort interface{}
}

func readHAWiring(t *testing.T, c client.Client, replicas int) haWiring {
	t.Helper()
	ctx := context.Background()
	w := haWiring{urlPorts: map[int32]bool{}}
	svcPort := func(name string) (corev1.ServicePort, bool) {
		svc := &corev1.Service{}
		if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespaceDefault}, svc); err != nil {
			return corev1.ServicePort{}, false
		}
		return svc.Spec.Ports[0], true
	}
	var ok bool
	if w.headless, ok = svcPort(resources.HeadlessServiceName(testDhcp4CR, resources.ComponentDhcp4)); !ok {
		t.Fatal("no headless Service")
	}
	for i := 0; i < replicas; i++ {
		p, ok := svcPort(resources.PerPodServiceName(testDhcp4CR, resources.ComponentDhcp4, i))
		if !ok {
			t.Fatalf("no per-pod Service %d", i)
		}
		w.perPod = append(w.perPod, p)
	}
	w.control, w.hasControl = svcPort(resources.ServiceName(testDhcp4CR, resources.ComponentDhcp4))

	list := &corev1.ConfigMapList{}
	if err := c.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	for _, cm := range list.Items {
		for _, data := range cm.Data {
			var cfg struct {
				Dhcp4 struct {
					Hooks []struct {
						Parameters struct {
							HA []struct {
								Peers []struct {
									URL string `json:"url"`
								} `json:"peers"`
								ListenerPort interface{} `json:"http-listener-port"`
							} `json:"high-availability"`
						} `json:"parameters"`
					} `json:"hooks-libraries"`
				} `json:"Dhcp4"`
			}
			if json.Unmarshal([]byte(data), &cfg) != nil {
				continue
			}
			for _, h := range cfg.Dhcp4.Hooks {
				for _, ha := range h.Parameters.HA {
					w.renderedListenerPort = ha.ListenerPort
					for _, p := range ha.Peers {
						u, err := url.Parse(p.URL)
						if err != nil {
							t.Fatalf("peer URL %q: %v", p.URL, err)
						}
						port, _ := strconv.Atoi(u.Port())
						w.urlPorts[int32(port)] = true
					}
				}
			}
		}
	}
	if len(w.urlPorts) == 0 {
		t.Fatal("no rendered peer URLs")
	}

	sts := &appsv1.StatefulSet{}
	if err := c.Get(ctx, types.NamespacedName{Name: resources.StatefulSetName(testDhcp4CR, resources.ComponentDhcp4),
		Namespace: testNamespaceDefault}, sts); err != nil {
		t.Fatalf("StatefulSet: %v", err)
	}
	for _, ctr := range sts.Spec.Template.Spec.Containers {
		for _, pr := range []*corev1.Probe{ctr.ReadinessProbe, ctr.LivenessProbe, ctr.StartupProbe} {
			switch {
			case pr == nil:
			case pr.TCPSocket != nil:
				w.probePorts = append(w.probePorts, pr.TCPSocket.Port.IntVal)
			case pr.HTTPGet != nil:
				w.probePorts = append(w.probePorts, pr.HTTPGet.Port.IntVal)
			}
		}
	}
	return w
}

// An HA server with an HTTP control socket: every peer URL, the headless
// Service and each per-pod Service (port and targetPort, which is what peers
// reach through the per-pod Service ClusterIP the init container puts in the
// URL) use the HA listener's port; the control Service targets the control
// socket. Without http-listener-port nothing changes from v0.0.36:
// socket-port is the HA port too, which works with the control socket on
// loopback.
func TestDhcp4HAListenerAndHTTPControlSocketPorts(t *testing.T) {
	csPort, explicitHA := int32(8001), int32(8100)
	cases := []struct {
		name       string
		address    string
		listener   *int32
		wantHAPort int32
	}{
		{"v0.0.36: loopback control socket, socket-port shared", "", nil, csPort},
		{"control socket beyond the pod, http-listener-port", testListenAny4, &explicitHA, explicitHA},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := haDhcp4Server(2)
			server.Spec.ControlSocket = &keav1alpha1.ControlSocket{
				SocketType: testSocketTypeHTTP, SocketAddress: tc.address, SocketPort: &csPort}
			server.Spec.HighAvailability.HTTPListenerPort = tc.listener
			r, c := newDhcp4Reconciler(t, nil, server)
			if err := reconcileDhcp4(r); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			w := readHAWiring(t, c, 2)
			if len(w.urlPorts) != 1 || !w.urlPorts[tc.wantHAPort] {
				t.Errorf("peer URL ports = %v, want only %d", w.urlPorts, tc.wantHAPort)
			}
			if w.renderedListenerPort != float64(tc.wantHAPort) {
				t.Errorf("rendered http-listener-port = %v, want %d", w.renderedListenerPort, tc.wantHAPort)
			}
			for i, p := range append([]corev1.ServicePort{w.headless}, w.perPod...) {
				if p.Port != tc.wantHAPort || p.TargetPort.IntVal != tc.wantHAPort {
					t.Errorf("HA Service %d: port %d targetPort %v, want %d", i, p.Port, p.TargetPort, tc.wantHAPort)
				}
			}
			if !w.hasControl || w.control.Port != csPort || w.control.TargetPort.IntVal != csPort {
				t.Errorf("control Service = %+v (exists %v), want port and targetPort %d", w.control, w.hasControl, csPort)
			}
			// Future guard, not evidence that probes work: the operator sets
			// no probes on Kea containers today, so this loop checks nothing
			// until one is added, and then insists it targets a real port.
			for _, p := range w.probePorts {
				if p != tc.wantHAPort && p != csPort {
					t.Errorf("a probe targets port %d, neither the HA listener nor the control socket", p)
				}
			}
			if cv := conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeConfigValid); cv == nil || cv.Status != condTrue {
				t.Errorf("ConfigurationValid = %+v, want True", cv)
			}
		})
	}
}

// A colliding control socket is reported and nothing is deployed; setting
// http-listener-port recovers it, and the wiring moves to the new port.
func TestDhcp4HAListenerCollisionRecovers(t *testing.T) {
	csPort := int32(8000)
	server := haDhcp4Server(2)
	server.Spec.ControlSocket = &keav1alpha1.ControlSocket{SocketType: testSocketTypeHTTP, SocketAddress: testListenAny4, SocketPort: &csPort}
	r, c := newDhcp4Reconciler(t, nil, server)
	if err := reconcileDhcp4(r); err == nil || !strings.Contains(err.Error(), "http-listener-port") {
		t.Fatalf("reconcile error = %v, want the collision naming http-listener-port", err)
	}
	if cv := conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeConfigValid); cv == nil || cv.Status != condFalse {
		t.Fatalf("ConfigurationValid = %+v, want False", cv)
	}
	if _, ok := statefulSetHash(t, c); ok {
		t.Fatal("StatefulSet created for a colliding configuration")
	}

	fixed := getDhcp4(t, c)
	haPort := int32(8100)
	fixed.Spec.HighAvailability.HTTPListenerPort = &haPort
	if err := c.Update(context.Background(), fixed); err != nil {
		t.Fatal(err)
	}
	if err := reconcileDhcp4(r); err != nil {
		t.Fatalf("reconcile after setting http-listener-port: %v", err)
	}
	if cv := conditionOf(getDhcp4(t, c), keav1alpha1.ConditionTypeConfigValid); cv == nil || cv.Status != condTrue {
		t.Errorf("ConfigurationValid = %+v, want True", cv)
	}
	w := readHAWiring(t, c, 2)
	if len(w.urlPorts) != 1 || !w.urlPorts[haPort] {
		t.Errorf("peer URL ports = %v, want only %d", w.urlPorts, haPort)
	}
	for i, p := range w.perPod {
		if p.Port != haPort || p.TargetPort.IntVal != haPort {
			t.Errorf("per-pod Service %d: port %d targetPort %v, want %d", i, p.Port, p.TargetPort, haPort)
		}
	}
}

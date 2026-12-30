# Health probes and status

The operator checks every DHCPv4, DHCPv6 and DHCP-DDNS server in two ways:

- **Pod probes.** The kubelet runs startup, liveness and readiness probes in the Kea container. These checks decide whether a pod is ready and whether its container restarts.
- **Instance status.** The operator runs Kea's `status-get` command in each Kea pod. It reports the result in the server's status, including how each HA server sees its peer.

Both use a control socket that the operator adds to the rendered configuration. That socket listens only on loopback.

The deprecated Control Agent gets neither.

## The probe control socket

Every rendered DHCPv4, DHCPv6 and DHCP-DDNS configuration has an extra HTTP control socket on `127.0.0.1`. The operator adds it at the end of `control-sockets`, after the socket you configure in `spec.controlSocket`. Your socket stays first, which is where the Stork agent finds it.

| Daemon | Probe port |
|---|---|
| DHCPv4 | 9204 |
| DHCPv6 | 9206 |
| DHCP-DDNS | 9253 |

Each daemon uses a different port, so a DHCPv4, a DHCPv6 and a DHCP-DDNS server can share a node with `hostNetwork`. The operator rejects a `controlSocket` that would take the probe port on loopback or on a wildcard address, and reports `ConfigurationValid=False` with a message naming the port. Kea itself would fail to start with "Address in use".

With `hostNetwork: true`, loopback is the node's loopback. Any process on the node can reach the socket, and nothing else on the node may already listen on the port.

The socket accepts every Kea command and has no authentication. Only processes in the pod can reach it, or on the node with `hostNetwork`.

## Pod probes

All three probes are `exec` probes running BusyBox `wget` against the probe socket. The Kea 3.0.2 images have no `curl`, and a Kea HTTP control socket only accepts POST, so `httpGet` cannot be used.

| Probe | Passes when | Timing |
|---|---|---|
| Startup | Kea answers `status-get` within 12 s | every 5 s, up to 5 minutes |
| Liveness | Kea answers `status-get` within 12 s | every 15 s; restarts the container after about 1 minute without an answer |
| Readiness | DHCPv4/DHCPv6: Kea answers, its DHCP sockets are open, and its service is not disabled by a lost database connection or a `dhcp-disable` command. A server with high availability must also have joined its partner; see below. DHCP-DDNS: Kea answers. | every 10 s, waiting 4 s for the answer; not ready after 3 failures |

Liveness checks only the Kea process. Unopened DHCP sockets and a missing HA peer never restart the container. A lost database does not either, with one limit:

- **Kea stops answering while a database reconnect attempt waits.** Kea answers control commands on the thread that also reconnects to the database. While an attempt waits on a database that does not answer at all, Kea answers nothing, then catches up. With all egress blocked on a test cluster, each attempt waited about 10 s on name resolution, so Kea was silent for 10 s out of every 13 s. An attempt that reaches the network but gets no answer waits up to `connect-timeout` (5 s by default).
- **Liveness waits 12 s for that reason.** In that test (`connect-timeout` 5 s, `reconnect-wait-time` 3 s), a 190-second outage caused one liveness failure and no restart. Keep `lease-database.connect-timeout` and `hosts-database.connect-timeout` under 10 s: with a longer one, four liveness probes in a row can fall inside blocked attempts during a long outage, and the kubelet restarts a Kea that was only waiting. Longer settings were not tested.
- **Readiness waits only 4 s.** During such an outage its reason alternates between `DatabaseUnavailable` and `KeaNotResponding`. The pod is not ready either way.

### Readiness of an HA server

A server with `highAvailability` is not ready while Kea is still joining the pair. Those are the HA states `waiting` (it does not know its partner's state yet), `syncing` (it is fetching the partner's leases) and `ready` (it has them and waits for the partner to notice). Kea serves no client in these states. The probe reports `HAJoining` and names the state.

This is what makes a rolling update of an HA pair keep its memfile leases. The StatefulSet replaces the higher ordinal first and replaces the other peer only when the new pod is ready. A new pod starts with an empty lease file, so it must not count as ready before it has fetched the leases from the peer that still holds them. Before this rule a pod was ready as soon as Kea answered, a few seconds before its first heartbeat; the other peer was then replaced at once, and the two new peers synchronized from each other with nothing.

Readiness still never waits for the peer to be up:

- **A standby is ready.** A hot standby serves no scope and is ready.
- **Losing the peer never makes a server unready.** A serving server stays in `load-balancing`, `communication-recovery` or `partner-down`, all of which are ready.
- **A server that starts alone becomes ready.** Kea moves it from `waiting` to `partner-down` when it has heard nothing from its partner for `max-response-delay` (60 s by default), and it serves alone.
- **A failing synchronization stops the rollout.** A new pod whose partner answers heartbeats but cannot hand over its leases stays in `syncing`, and so stays unready. The rolling update does not go on to the peer that holds the leases, and that peer keeps serving.
- **Peer Services publish unready pods.** The per-pod Services the HA peers reach each other through set `publishNotReadyAddresses: true`, so a pod that is not ready stays reachable by its partner. Joining needs that.

Readiness alone does not cover one case. If a new pod cannot reach a partner that is running, for the whole of `max-response-delay`, Kea takes the partner for dead and the new pod serves alone with an empty lease file. It is then ready. That happens when the two revisions of a rolling update cannot talk to each other, for example after a change of the HA listener port or its TLS settings, or when a NetworkPolicy blocks the peers. For a DHCPv4 pair the operator therefore does not leave the pace of a rolling update to readiness: it clears each pod itself, on what the servers report and the leases they hold; see [Rolling updates of an HA pair](ha.md#rolling-updates-of-an-ha-pair). A DHCPv6 server with `high-availability`, which the operator does not manage as a pair (see [High Availability](crds.md#high-availability)), has only the readiness rule: before a change that keeps its peers from reaching each other, export the leases as described in [Preserving memfile leases](ha.md#preserving-memfile-leases).

A failing readiness probe prints its reason first, for example `DatabaseUnavailable: DHCP service is disabled until the database connection is restored`. The kubelet records that line in the pod's `Unhealthy` event.

A ready pod means Kea is up with its configuration loaded. It does not prove that clients can reach it: broadcasts may not reach the pod's network at all. Test lease allocation separately.

## Instance status

On every reconcile of a `KeaDhcp4Server` or `KeaDhcp6Server`, the operator runs `status-get` in each running Kea pod. It uses a fixed command (`wget`, no shell) through the Kubernetes exec API, and records the result in `status.instances`:

```yaml
status:
  instances:
  - pod: ha-dhcp4-0
    health: Ready          # Ready, NotReady or Unknown
    observedTime: "2026-12-06T10:00:00Z"
    ha:
      serverName: server1
      role: primary
      state: partner-down
      peerName: server2
      peerRole: standby
      peerLastState: unavailable
      communicationInterrupted: true
      peerObservationAgeSeconds: 42
```

**Pod selection.** The operator only execs into pods that its own workload controls: directly for a StatefulSet, or through a ReplicaSet that the Deployment controls. It skips pods whose labels match but which belong to something else.

**`health` and `reason`.** The `reason` field explains a `health` other than `Ready`:

| Reason | Meaning |
|---|---|
| `KeaNotRunning` | The Kea container is not running (the message names, for example, `CrashLoopBackOff` and the restart count). The operator does not exec. |
| `KeaNotResponding` | The container is running, the operator ran the command in it, and Kea did not answer within 4 s (the message carries `wget`'s error, such as `download timed out` or `Connection refused`). A hung Kea shows this until the liveness probe restarts it. |
| `StatusGetFailed` | Kea answered `status-get` with an error. |
| `DatabaseUnavailable` | Kea disabled its service after losing a database connection. |
| `DHCPSocketsNotReady` | Kea has not opened its DHCP sockets (the message includes Kea's errors). |
| `ServiceDisabled` | The service was disabled with `dhcp-disable`. |
| `HAJoining` | A server with high availability has started and has not finished joining its partner. The message names the HA state (`waiting`, `syncing` or `ready`). It persists when the synchronization with the partner keeps failing. |
| `HAStateUnknown` | A server with high availability answered `status-get` without its HA state. |
| `StatusCollectionDenied` | The operator may not exec into the pod. The health is `Unknown`. See [RBAC](#rbac). |
| `StatusCollectionFailed` | The operator could not run the command in the pod, or could not read the response. The health is `Unknown`. |

**Polling.** HA servers are collected again every 30 seconds, because nothing else tells the operator that HA state changed. Servers that are not ready are also collected every 30 seconds. A ready standalone server is collected only when something changes.

## Conditions

**`Ready`** follows the ready replicas that the readiness probes decide. When some replicas are not ready, the reason names the most basic cause among the instances, in this order: `KeaNotRunning`, `KeaNotResponding`, `StatusGetFailed`, `DatabaseUnavailable`, `DHCPSocketsNotReady`, `ServiceDisabled`, `HAStateUnknown`, `HAJoining`. The message lists the affected pods. When there is no specific cause, the reason is `DeploymentProgressing`, as before. An invalid configuration still sets `Ready=False` with the reason `ConfigurationInvalid`.

**`HADegraded`** (HA servers only) is independent of `Ready`. A server that has lost its peer keeps serving, so `Ready` can stay `True` while `HADegraded` is `True`.

| Status | Reason | When |
|---|---|---|
| `True` | `PeerCommunicationInterrupted` | A server reports that communication with its peer is interrupted. The message names the server, its HA state, and the age of its last observation of the peer at the collection time. |
| `False` | `PeersInTouch` | Every server that reported HA status is in touch with its peer. |
| `Unknown` | `StatusCollectionDenied` or `StatusCollectionFailed` | The operator could not collect the status of a running server. It is not reported as degraded. |
| `Unknown` | `NoHAStatusCollected` | No running server reported HA status. |

**`ConfigurationApplied`** (DHCPv4 and DHCPv6 servers) tells whether the pods run the latest configuration. `Ready` cannot tell. During a rollout, and when Kea rejects the new configuration, the pods of the previous revision keep serving with the previous configuration, and `Ready` stays `True` because of them.

| Status | Reason | When |
|---|---|---|
| `False` | `RevisionProgressing` | The latest revision is rolling out. The message counts the replicas that run it and are ready, and names the pods of an earlier revision that still serve. |
| `False` | `RevisionFailed` | A pod of the latest revision failed to start. The message carries Kea's error, for example `DHCP4_INIT_FAIL failed to initialize Kea server: configuration error ... does not match the prefix of a subnet`. It also says which pods of an earlier revision still serve. A Deployment that exceeds its `progressDeadlineSeconds` reports this too. |
| `True` | `RevisionApplied` | Every replica runs the latest revision and is ready. |
| `False` | `ConfigurationInvalid`, `CredentialsUnavailable`, `ConfigApplyError`, `ModeChangeRequiresMigration`, `StorageChangeRequiresMigration` | The operator stopped before rolling the generation out. The `ConfigurationValid`, `Ready` or `Degraded` condition says why. |
| `False` | `CredentialsRolloutPending` | A referenced credential Secret was rotated, and the restart that applies it is held back to keep memfile leases. The pods keep serving with the previous credential. |
| `Unknown` | `AppliedGenerationUnknown` | The pods keep a pod template from a release before v0.0.36, and the operator cannot tell whether that template includes the latest spec change. |
| `Unknown` | `StatusCollectionFailed` | The operator could not list the pods. |

**Which generation it describes.** The condition's `observedGeneration` is the generation of the resource it was computed for.

**Which pods belong to the latest revision.** The Deployment or StatefulSet controller decides, not readiness. For a Deployment, the pods of the ReplicaSet that carries the Deployment's current revision. For a StatefulSet, the pods labeled with its `updateRevision`. The message names that revision, for example `Deployment revision 3`.

- **An old ready pod never counts for a newer revision.** Until the workload controller has picked up a new pod template, the condition stays `RevisionProgressing`.
- **A failure does not carry over.** A pod of a rejected revision that is still crash-looping does not count against the corrected revision that follows it.

**Where Kea's error comes from.** The Kea container reports the end of its log as its termination message when it exits with an error (`terminationMessagePolicy: FallbackToLogsOnError`). The operator quotes the last `ERROR` or `FATAL` line, at most 600 characters, and masks values that follow `password`, `secret` or `token`. With `loggers` that send Kea's log only to a file, the message has the exit code alone; `kubectl logs --previous` shows the rest.

**What a failed revision looks like.** With a pool outside its subnet on a standalone server:

```yaml
conditions:
- type: Ready
  status: "True"
  reason: DeploymentReady
- type: ConfigurationValid
  status: "True"
  reason: ConfigRendered
- type: ConfigurationApplied
  status: "False"
  reason: RevisionFailed
  observedGeneration: 2
  message: >-
    Deployment revision 2 failed to start: dhcp4-7c9f-x2k4q: the dhcp4 container exited with code 1 (4 restarts):
    DHCP4_INIT_FAIL failed to initialize Kea server: configuration error using file '/etc/kea/kea-dhcp4.conf': ...
    does not match the prefix of a subnet: 10.88.0.0/16 to which it is being added (/etc/kea/kea-dhcp4.conf:3:12).
    Pods of an earlier revision are still serving: dhcp4-5d8b-q7m2c
```

Fix the spec, and the next revision replaces the failed one: `RevisionProgressing` while its pods start, then `RevisionApplied`.

**Held restarts.** To keep memfile leases, the operator can hold back a restart and keep the existing pod template. The workload then has no newer revision to roll out, so the condition also looks at what is held. `Ready` is not affected: the pods keep serving.

- **`RestartPending=True`: the new release's pod template is held.** Kea's configuration is unchanged, so `ConfigurationApplied` stays `True`.
- **`CredentialsRolloutPending=True`: a rotated credential is held.** The pods still use the previous credential, so `ConfigurationApplied` is `False` with the reason `CredentialsRolloutPending`. It returns to `True` once the replacement pods are ready. That happens after the next configuration change, or after you approve the restart with the annotation the message names. In between, it reports `RevisionProgressing` like any rollout.
- **`RestartPending=True` on a workload from v0.0.35 or earlier, with a spec change the old release never reconciled.** Those releases did not record which generation they rendered into the pod template. The operator compares the resource's generation with `status.observedGeneration` as the old release left it:
  - **They match.** The old release rendered this generation, only the operator's template is held, and `ConfigurationApplied` is `True`.
  - **They differ.** The spec changed while no operator reconciled it, for example during the upgrade. A change to the Kea configuration is still detected and rolled out. A change to the pod only (image, resources, placement) cannot be told apart from the operator's own template changes. The operator keeps the hold instead of restarting on a guess, and reports `ConfigurationApplied=Unknown` with the reason `AppliedGenerationUnknown`. The next spec change, or approving the restart, applies the current template and ends this state.

**Polling.** While the condition is not `True`, the operator looks again every 30 seconds, whatever `Ready` says.

**`RolloutBlocked`** (DHCPv4 HA pairs whose leases live in the pods) tells whether a rolling update is waiting for something the operator will not go on without. The operator clears each pod of such a pair for replacement itself, and only on evidence that the other pod holds the leases. `True` names what is missing (`PeerSettingsChanged`, `LeaseReplicationDisabled`, `LeaseHolderNotConfirmed`, `ReplacementNotJoined`, `ReplacementIsolated` or `ReplacementMissingLeases`) and what to do; a Warning event with the same reason is sent once. `False` has the reason `RolloutInProgress`, `NoRolloutPending` or `LeaseProtectionWaived`. The reasons, the actions and the approval are described in [Rolling updates of an HA pair](ha.md#rolling-updates-of-an-ha-pair). While a rollout goes on the operator looks again every 5 seconds, and every 30 seconds while it is blocked.

These conditions keep four situations apart:

- **The operator could not collect the status.** `HADegraded` is `Unknown`.
- **A server reports that it lost its peer.** `HADegraded` is `True`, and the message gives the age of the last observation.
- **A Kea instance is not ready.** `Ready` is `False` with that instance's reason.
- **The latest configuration is not running.** `ConfigurationApplied` is `False`, and `Ready` still describes the pods that serve.

## RBAC

Collecting the instance status needs `create` on `pods/exec`. This grants running any command in the containers wherever the grant applies, so the operator keeps it narrow:

- **Namespaced only.** The grant is a namespaced Role (`config/rbac/pod_exec_role.yaml`) and appears in the CSV's namespaced `permissions`, never in `clusterPermissions`. `test/bundle` enforces this.
  - **OLM, AllNamespaces install:** OLM grants it in every namespace.
  - **OLM, OwnNamespace or SingleNamespace install:** OLM grants it only in the target namespace. Kea pods in other namespaces, including the default `kea-system` when it is not the target, report `StatusCollectionDenied`.
  - **`make deploy`:** The Role exists only in the operator's namespace.
- **Fixed commands.** The operator runs only the fixed `wget` command shown above, and only in pods its workloads control. During the rolling update of a DHCPv4 HA pair it also runs a fixed script that counts the pod's leases with Kea's read-only `lease4-get-page` command on the same loopback socket. While a pod rendered before template revision 6 is being replaced, it runs `cat /etc/kea/kea-dhcp4.conf` and a fixed script that prints the lease files in `/var/lib/kea`, to read up to 16 MiB of them, in the pods of that earlier revision, which have no such socket, and in the revision-6 pod that has replaced the first of them; see [Pods of an earlier release](ha.md#pods-of-an-earlier-release). None of these changes anything in Kea or in the pod.
- **The ClusterRole is barely wider.** It only gains `get` on `replicasets`, to check that pods belong to a Deployment.

To collect the status in another namespace without widening the install, bind the Role there:

```bash
oc create role kea-dhcp-pod-exec --verb=create --resource=pods/exec -n <namespace>
oc create rolebinding kea-dhcp-pod-exec --role=kea-dhcp-pod-exec \
  --serviceaccount=<operator-namespace>:ocp-kea-dhcp-controller-manager -n <namespace>
```

Denied collection changes nothing in the probes and `Ready`, which work without it. It does stop the rolling update of a DHCPv4 HA pair with leases in its pods: the operator cannot see what the servers hold, clears no pod, and reports `RolloutBlocked=True`. Bind the Role as above, or approve the rollout as the condition describes.

## Upgrading to template revision 6

Template revision 6 adds the probes, and the configuration gains the probe socket. On upgrade:

- **Database lease backends:** the workloads move to revision 6 at once, and their pods roll once.
- **Memfile workloads:** they keep their template, as for every template change, and report `RestartPending=True`. The configuration change from the probe socket is not treated as a reason to restart them. To move them to revision 6, approve the restart as described in [Operator upgrades and memfile leases](crds.md#operator-upgrades-and-memfile-leases), or let the next spec change apply it. For a DHCPv4 HA pair the rolling update that follows is stepped by the operator, which cannot ask pods of an earlier revision what they hold: it reads their lease files, and waits with `RolloutBlocked=True` when they do not show that every lease is kept; see [Upgrading the operator with memfile leases](ha.md#upgrading-the-operator-with-memfile-leases). Until then:
  - Their pods have no probes, and `Ready` is decided as before, from the running containers.
  - Their pods have no probe socket, so the operator does not exec into them. `status.instances` stays empty, and an HA server reports `HADegraded=Unknown` with reason `RestartPending`.
  - Their pods keep mounting the configuration objects of the release that started them, which the operator no longer writes; see [Configuration objects](crds.md#configuration-objects). A container restart during the hold therefore starts Kea with the same configuration as before the upgrade.

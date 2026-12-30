# High Availability DHCP Deployment Guide

This guide walks through deploying a Kea DHCPv4 server in **High Availability (HA) load-balancing mode** on OpenShift, including an optional MySQL backend using the Percona XtraDB Cluster Operator.

## Table of Contents

- [Architecture Overview](#architecture-overview)
- [Prerequisites](#prerequisites)
- [Step 1: Install the Kea DHCP Operator](#step-1-install-the-kea-dhcp-operator)
- [Step 2: Prepare the Namespace](#step-2-prepare-the-namespace)
- [Step 3: Deploy a Basic HA Server (memfile)](#step-3-deploy-a-basic-ha-server-memfile)
- [Step 4: Verify HA Status](#step-4-verify-ha-status)
- [Step 5: Test DHCP Lease Acquisition](#step-5-test-dhcp-lease-acquisition)
- [Rolling updates of an HA pair](#rolling-updates-of-an-ha-pair)
- [Changing between standalone and HA](#changing-between-standalone-and-ha)
- [Appendix A: HA with MySQL Backend (Percona XtraDB)](#appendix-a-ha-with-mysql-backend-percona-xtradb)
- [Appendix B: HA on a Secondary Network (NAD)](#appendix-b-ha-on-a-secondary-network-nad)
- [Troubleshooting](#troubleshooting)

---

## Architecture Overview

In HA mode, the operator deploys a **StatefulSet** with 2 replicas instead of a Deployment. Each pod runs the same Kea configuration except for the `this-server-name` field, which identifies the pod's role in the HA cluster.

```
                    ┌──────────────────────────────┐
                    │      KeaDhcp4Server CR        │
                    │      (replicas: 2, HA)        │
                    └──────────┬───────────────────┘
                               │ creates
          ┌────────────────────┼────────────────────┐
          │                    │                     │
          ▼                    ▼                     ▼
   ┌─────────────┐   ┌────────────────┐   ┌────────────────┐
   │  Headless   │   │   ConfigMap-0  │   │   ConfigMap-1  │
   │  Service    │   │ (server1)      │   │ (server2)      │
   │  (-hl)      │   └────────┬───────┘   └────────┬───────┘
   └─────┬───────┘            │                     │
         │            ┌───────▼───────┐     ┌───────▼───────┐
         │            │    Pod-0      │     │    Pod-1      │
         └──DNS──────►│  kea-dhcp4    │◄───►│  kea-dhcp4    │
                      │  (primary)    │ HA  │  (secondary)  │
                      └───────────────┘     └───────────────┘
```

The operator handles:
- **Per-ordinal ConfigMaps** — each pod gets a config with its own `this-server-name`
- **Init container** — selects the correct config based on pod ordinal and resolves DNS hostnames to IPs in peer URLs
- **Headless Service** — provides stable DNS names (`pod-0.svc-hl.ns.svc.cluster.local`)
- **HA listener** — Kea binds the HA hook's listener to this server's peer URL, which the init container points at the pod IP. Its port is `high-availability.http-listener-port` or, when that is unset, `control-socket.socket-port`. An HTTP control socket on the same port must stay on loopback (Kea's default, `127.0.0.1`); to reach it from outside the pod, give the HA listener its own port (see [HA Listener Port and HTTP Control Sockets](crds.md#ha-listener-port-and-http-control-sockets))
- **Hook injection** — `libdhcp_lease_cmds.so` and `libdhcp_ha.so` are automatically added
- **Pod anti-affinity** — HA pods are automatically spread across different nodes using preferred pod anti-affinity on `kubernetes.io/hostname`, ensuring primary and secondary peers don't share the same node (soft constraint — won't block scheduling if only one node is available)
- **Static peer addresses** — optionally assign fixed IP addresses to each peer on the NAD interface via the `address` field on each peer

Each StatefulSet ordinal takes the peer at the same position in `peers` as its identity, so `replicas` must not exceed the number of declared peers and peer names must be unique. A spec that breaks either rule, or that the renderer rejects for any ordinal, sets `ConfigurationValid=False` and nothing is written. Each configuration revision is written to its own per-ordinal objects, `<cr>-dhcp4-<ordinal>-<revision>` (and `<cr>-dhcp4-config-<ordinal>-<revision>` Secrets when credentials are referenced), and the StatefulSet switches to them only after all of them were written. The StatefulSet object records the current and previous revision in the `kea.openshift.io/config-revision` and `kea.openshift.io/previous-config-revision` annotations. If a write fails, the StatefulSet keeps referencing the previous, complete revision, the CR reports `Degraded=True` with reason `ConfigApplyError`, and the next reconcile retries. Older revisions are removed as described in [Configuration objects](crds.md#configuration-objects): not while a rollout is in progress, and only once no pod mounts them.

---

## Prerequisites

- OpenShift 4.14+ or Kubernetes 1.28+ cluster
- `oc` or `kubectl` CLI with cluster-admin access
- The Kea DHCP Operator installed (see Step 1)
- For NAD-based deployments: OVN-Kubernetes with secondary network support

---

## Step 1: Install the Kea DHCP Operator

The operator should be installed in the `kea-dhcp-operator` namespace. This is separate from the `kea-system` namespace where DHCP server workloads run.

Install via the OLM bundle:

```bash
oc new-project kea-dhcp-operator || oc project kea-dhcp-operator
operator-sdk run bundle quay.io/mooyeg/ocp-kea-dhcp-bundle:v0.0.6 \
  -n kea-dhcp-operator --timeout 5m
```

Verify the operator is running:

```bash
kubectl get pods -n kea-dhcp-operator -l control-plane=controller-manager
```

Expected output:

```
NAME                                               READY   STATUS    RESTARTS   AGE
ocp-kea-dhcp-controller-manager-xxxxx-xxxxx        1/1     Running   0          30s
```

> **Note:** The operator runs in `kea-dhcp-operator` but manages DHCP servers in `kea-system` (or custom namespaces). On startup, it automatically creates `kea-system` and, on OpenShift, the `kea-dhcp` SCC.

---

## Step 2: Prepare the Namespace

The operator automatically creates the `kea-system` namespace on startup and, on OpenShift, applies the `kea-dhcp` SCC. When you deploy DHCP servers to `kea-system`, the operator also auto-binds the SCC to each server's ServiceAccount — no manual `oc adm policy` commands are needed.

> **Custom namespaces:** You can deploy DHCP servers in any namespace, but outside `kea-system` you must manually apply the SCC and bind it to the service account:
>
> ```bash
> oc apply -f config/scc/kea-dhcp-scc.yaml   # one-time, cluster-scoped
> oc adm policy add-scc-to-user kea-dhcp -z <cr-name>-kea -n <your-namespace>
> ```
>
> The service account name follows the pattern `<cr-name>-kea`. If your CR is named `my-dhcp`, the SA will be `my-dhcp-kea`.

---

## Step 3: Deploy a Basic HA Server (memfile)

This is the simplest HA deployment using the default in-memory lease file backend. No external database is required.

### 3.1 Peer URLs

Peer URLs are **optional**. If you omit the `url` field, the operator auto-generates it from the StatefulSet DNS convention:

```
http://<cr-name>-<component>-<ordinal>.<cr-name>-<component>-hl.<namespace>.svc.cluster.local:<port>/
```

For a CR named `dhcp4-ha` in namespace `kea-system` with port 8000:

| Peer Index | Auto-generated URL |
|------------|-------------------|
| 0 | `http://dhcp4-ha-dhcp4-0.dhcp4-ha-dhcp4-hl.kea-system.svc.cluster.local:8000/` |
| 1 | `http://dhcp4-ha-dhcp4-1.dhcp4-ha-dhcp4-hl.kea-system.svc.cluster.local:8000/` |

You can still set `url` explicitly on any peer to override the auto-generated value.

### 3.2 Create the KeaDhcp4Server CR

```yaml
apiVersion: kea.openshift.io/v1alpha1
kind: KeaDhcp4Server
metadata:
  name: dhcp4-ha
  namespace: kea-system
spec:
  replicas: 2

  interfaces-config:
    interfaces: ["net1"]           # NAD interface (not eth0)
    dhcp-socket-type: raw

  placement:
    podAnnotations:
      k8s.v1.cni.cncf.io/networks: "dhcp-net"   # Your NAD name

  # Subnet configuration
  subnet4:
    - id: 1
      subnet: "192.168.1.0/24"
      pools:
        - pool: "192.168.1.100 - 192.168.1.200"
      option-data:
        - name: routers
          data: "192.168.1.1"
        - name: domain-name-servers
          data: "8.8.8.8, 8.8.4.4"

  # Lease storage (default: memfile)
  lease-database:
    type: memfile
    persist: true
    lfc-interval: 3600

  # HTTP control socket (required for HA peer communication)
  control-socket:
    socket-type: http
    socket-port: 8000

  # Global timers
  valid-lifetime: 43200
  renew-timer: 21600
  rebind-timer: 32400

  # High Availability
  high-availability:
    this-server-name: server1    # Overridden per-pod automatically
    mode: load-balancing
    heartbeat-delay: 10000
    max-response-delay: 60000
    max-ack-delay: 10000
    max-unacked-clients: 10
    peers:
      - name: server1
        role: primary
        auto-failover: true
        # address: "10.200.0.5"    # Optional: static IP on NAD (must be in subnet, outside pool)
      - name: server2
        role: secondary
        auto-failover: true
        # address: "10.200.0.6"    # Optional: static IP on NAD (must be in subnet, outside pool)
    # URLs are auto-generated by the operator. To override, add:
    #   url: "http://custom-host:8000/"

  # Logging
  loggers:
    - name: kea-dhcp4
      severity: INFO
      output-options:
        - output: stdout
```

Apply it:

```bash
kubectl apply -f dhcp4-ha.yaml
```

### 3.3 Wait for Pods

```bash
kubectl get pods -n kea-system -l app.kubernetes.io/instance=dhcp4-ha -w
```

Both pods should reach `Running 1/1` within 30-60 seconds:

```
NAME               READY   STATUS    RESTARTS   AGE
dhcp4-ha-dhcp4-0   1/1     Running   0          45s
dhcp4-ha-dhcp4-1   1/1     Running   0          45s
```

---

## Step 4: Verify HA Status

### 4.1 Check HA State Transitions

Both pods should transition through `WAITING → SYNCING → READY → LOAD-BALANCING`:

```bash
kubectl logs -n kea-system dhcp4-ha-dhcp4-0 -c dhcp4 | grep HA_STATE_TRANSITION
```

Expected output:

```
HA_STATE_TRANSITION server1: server transitions from WAITING to SYNCING state, partner state is WAITING
HA_STATE_TRANSITION server1: server transitions from SYNCING to READY state, partner state is WAITING
HA_STATE_TRANSITION server1: server transitions from READY to LOAD-BALANCING state, partner state is READY
```

### 4.2 Verify Heartbeats

Ongoing heartbeats confirm HA peering is healthy:

```bash
kubectl logs -n kea-system dhcp4-ha-dhcp4-0 -c dhcp4 | grep -c "ha-heartbeat"
```

### 4.3 Check CR Status

```bash
kubectl get keadhcp4servers -n kea-system
```

```
NAME       READY     REPLICAS   AGE
dhcp4-ha   Running   2          2m
```

### 4.4 Check Init Container DNS Resolution

The init container resolves peer hostnames to IPs. It never prints the selected configuration, because that file holds the expanded database credentials. Verify it worked:

```bash
kubectl logs -n kea-system dhcp4-ha-dhcp4-0 -c config-selector
```

```
Selected config for ordinal 0
Resolved dhcp4-ha-dhcp4-0.dhcp4-ha-dhcp4-hl.kea-system.svc.cluster.local -> 10.x.x.x
Resolved dhcp4-ha-dhcp4-1.dhcp4-ha-dhcp4-hl.kea-system.svc.cluster.local -> 10.x.x.x
```

---

## Step 5: Test DHCP Lease Acquisition

### 5.1 Create a Test Client Pod

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: dhcp-test-client
  namespace: kea-system
spec:
  containers:
    - name: client
      image: busybox:1.37
      command: ["sleep", "infinity"]
```

```bash
kubectl apply -f dhcp-test-client.yaml
```

### 5.2 Request a DHCP Lease

```bash
# Create a udhcpc script (busybox doesn't ship one by default)
kubectl exec -n kea-system dhcp-test-client -- sh -c '
cat > /tmp/udhcpc.sh << "SCRIPT"
#!/bin/sh
case "$1" in
  bound|renew)
    ip addr flush dev $interface
    ip addr add $ip/$mask dev $interface
    [ -n "$router" ] && ip route add default via $router dev $interface
    ;;
esac
SCRIPT
chmod +x /tmp/udhcpc.sh
udhcpc -i eth0 -n -q -t 5 -s /tmp/udhcpc.sh'
```

Expected output:

```
udhcpc: started, v1.37.0
udhcpc: broadcasting discover
udhcpc: broadcasting select for 192.168.1.100, server 192.168.1.x
udhcpc: lease of 192.168.1.100 obtained from 192.168.1.x, lease time 43200
```

### 5.3 Verify Lease in Server Logs

```bash
kubectl logs -n kea-system dhcp4-ha-dhcp4-0 -c dhcp4 | grep DHCP4_LEASE_ALLOC
```

---

## Rolling updates of an HA pair

Applies to a `KeaDhcp4Server` with `highAvailability` whose leases live in the pods (memfile without `leaseStorage`, the default) and whose two active servers both run in its StatefulSet. The two pods are then each other's only copy of the leases, and a rolling update must not replace the second pod before the first replacement holds them.

The operator steps such a rollout itself. It keeps the StatefulSet's rolling-update partition (`spec.updateStrategy.rollingUpdate.partition`) above every pod it has not cleared, and lowers it one pod at a time:

1. A new pod template is stored with the partition at the number of replicas, so the StatefulSet controller replaces nothing yet.
2. The pod with the highest ordinal is cleared when both servers serve in the pair's normal state (`load-balancing` or `hot-standby`), each sees the other in that state, and the pod that stays holds at least as many leases as the pod to be replaced. The operator reads this from the servers: `status-get` and a count of the lease records, in each pod.
3. The other pod is cleared by the same test once the replacement has joined. Then the partition returns to the number of replicas.

A pod's readiness and the passing of time never clear a pod. A replacement that is ready but has not fetched the leases, for whatever reason, keeps the other pod in place for as long as it takes. The partition stored in the StatefulSet is the only record of progress, so an operator that restarts continues at the same step.

Backup servers (`role: backup`) are replaced without this test. Pairs with a database lease backend or lease storage on persistent volumes, pairs with one active server outside the StatefulSet, and DHCPv6 servers are not stepped: their pods are replaced as soon as each new pod is ready.

### When a rollout stops

`RolloutBlocked=True` on the resource says what keeps the rollout from going on, and a Warning event with the same reason is sent once. The pods not yet replaced keep serving with their leases the whole time.

| Reason | What it means | What to do |
|---|---|---|
| `PeerSettingsChanged` | The new template changes how the peers reach each other: mode, peer names, roles, URLs (the HA listener port is part of them) or TLS. An old and a new pod could not synchronize. Refused before any pod is replaced. | Withdraw that change, or see [Changes the peers must make together](#changes-the-peers-must-make-together). |
| `LeaseReplicationDisabled` | `sync-leases` or `send-lease-updates` is `false`: a new pod never holds its partner's leases. Refused before any pod is replaced. | Turn them back on, or approve the rollout if the leases do not matter. |
| `LeaseHolderNotConfirmed` | Before a pod of the previous template is replaced: the two servers are not in step, or their leases could not be counted. The message gives each server's HA state. For pods of an earlier release, the lease files do not show that the pod that stays holds every lease; the message says what is missing. | Restore communication between the pods. If the operator could not exec into the pods, see [RBAC](health.md#rbac). For pods of an earlier release, see [Pods of an earlier release](#pods-of-an-earlier-release). |
| `ReplacementNotJoined` | The new pod does not run, does not answer, or has not finished joining its partner. Reported after two minutes; a join normally takes seconds. | Look at the new pod (`kubectl describe`, logs). Correcting the resource replaces that pod again, not the one that holds the leases. |
| `ReplacementIsolated` | The new pod serves without its partner while the other pod serves too. It started with an empty lease database, so it can offer addresses that are leased to other clients. Reported at once. | Restore communication between the pods (NetworkPolicy, peer Services), or withdraw the change. See below. |
| `ReplacementMissingLeases` | The new pod serves next to its partner but holds fewer leases. Kea does not fetch the leases again when two servers that both served alone find each other. | Delete the pod the message names. It starts again and synchronizes before it serves. |

The condition is `False` with the reason `RolloutInProgress` while a rollout goes on, and `NoRolloutPending` at rest. Resources the operator does not step have no `RolloutBlocked` condition.

**An isolated replacement.** The operator never replaces the remaining lease holder in this state, so the leases themselves stay safe. It does not stop the isolated pod from answering clients: both servers take the other for dead and answer every client, the new one without knowing what is leased. Kea probes an address before offering it only when `ping-check` is configured. Treat `ReplacementIsolated` as urgent. The way out is always one of: restore communication (then delete the replacement if it reports `ReplacementMissingLeases`), or withdraw the change, which replaces the isolated pod with one of the previous template.

### Pods of an earlier release

Pods rendered before template revision 6 (v0.0.40 and earlier) have no probe control socket, so the operator cannot ask them for their HA state or their leases. For the one rollout that replaces them, it reads what each server wrote instead. In each such pod it runs two fixed commands: `cat` of the configuration the server was started with, and a script that prints the server's lease files. Neither talks to Kea or changes anything. In the second step it runs the same two commands in the revision-6 replacement too: the replacement is asked for its HA state like any pod of the current release, and its lease files are read as well, to compare them with those of the pod of the earlier release that is still there.

This comparison of lease records applies only to that rollout, while a pod of an earlier release is still there. Every other rollout, from one revision-6 template to the next, asks both servers and compares their lease counts, as described above.

**What is read.** The lease file is the one the running configuration names (`lease-database.name`, by default `kea-leases4.csv`), together with the files Kea's lease file cleanup keeps beside it (`.completed`, `.2`, `.1`). The operator replays them as Kea does when it starts: in Kea's order, a later row for an address replaces an earlier one, and a row with a lifetime of zero removes the lease. The result is the set of leases, not a number of rows; renewals, released and expired leases, and rows a cleanup has not yet removed do not count. Two servers agree on a lease when both record it for the same address, hardware address, client identifier, subnet and state, and the server that stays records an expiry at least as late.

A reading is refused rather than interpreted when the files changed while they were read (a cleanup moved them), when a row cannot be read, when a file ends in the middle of a row or has no header yet (the server was writing it), or when the files are larger than 16 MiB. An unfinished row is not skipped: it may renew or remove a lease. The operator reads again at the next reconcile.

The pod's clock is read after its files. The two pods' clocks may differ, so a lease of the pod to be replaced counts until both clocks say it is over, and it counts as held by the pod that stays only while it has not expired by that pod's own clock.

**First step: both pods are of the earlier release.** The pod with the highest ordinal is replaced only when all of this holds:

| What must hold | What it shows |
|---|---|
| The configuration the other pod runs with has the HA settings of the new template (mode, peer names, roles, listener scheme and port, TLS and authentication). | The replacement can synchronize with it. |
| Kea is running in the other pod. | It is there to synchronize from. |
| The other pod's lease files record every lease in the files of the pod to be replaced that has not expired by both clocks, and none of those records has expired by the other pod's own clock. | Nothing is held only by the pod that leaves. Equal counts with different leases do not pass. A lease that still runs for its client but is over by the clock of the pod that stays does not pass either: that pod would give the address away. |
| Among the leases the two record identically and neither has let expire, the newest was obtained or renewed no more than 10 minutes ago, more than 60 seconds after Kea last started in the other pod, and is not dated after both pods' clocks. | That Kea process took part in the pair that recently: it either answered that client or accepted the lease from its partner. Agreement that dates from before a restart, or from before the pods lost each other, does not pass. Neither does an expired lease, or a lease dated in the future, which was written before a clock was set back. The 60 seconds allow for the date having come from the other pod's clock. |
| The two pods' clocks are within 60 seconds. | Kea has not stopped replicating because of clock skew. |

A pair whose clients are quiet waits until one of them obtains or renews a lease that Kea writes down. Kea does not write a renewal that comes in the first quarter of a lease's lifetime (`cache-threshold`); clients normally renew at half.

**Second step: the remaining pod of the earlier release.** The replacement answers, so it is asked: it must serve in the pair's normal state and see its partner in that state, and its lease files must record every unexpired lease in the files of the pod to be replaced, none of them expired by the replacement's own clock. The two pods' clocks must be within 60 seconds here too. A replacement that reached the normal state without fetching the leases, which Kea allows after the two served apart, is reported as `ReplacementMissingLeases` and the earlier pod stays.

**When the files do not show it.** Nothing is replaced, and `RolloutBlocked=True` says why. The operator does not guess in any of these cases:

| Case | Reported |
|---|---|
| `persist` is `false`, the lease backend's file is outside `/var/lib/kea`, or `sanity-checks.lease-checks` makes Kea change leases as it loads them | At once: the files can never show it. |
| The operator may not exec into the pods | At once; see [RBAC](health.md#rbac). |
| The files could not be read in one piece, or a pod's configuration could not be read | After two minutes, and read again at every reconcile. |
| A lease is missing from the pod that stays or has expired by its clock, the pods have no unexpired lease in common, their newest common lease is too old, dated in the future or not clearly newer than a restart, or the clocks differ | After two minutes; the message names an address or the age. |
| The pod that would stay is itself a replacement of this rollout, or is down | After two minutes. A replacement is not replaced again on the word of a pod that cannot be asked. |

The way out is the one that applied to every template change before revision 6: export the leases from one pod, approve the rollout with the `kea.openshift.io/approve-lease-loss` value the condition names, and import them into each new pod, as described in [Preserving memfile leases](#preserving-memfile-leases). Restoring what the message names (communication between the pods, a client renewal) lets the rollout go on without that.

**What lease files cannot show.** They are what a server wrote, not what it will do next:

- The newest common lease shows that the server that stays took part in the pair up to 10 minutes ago, not that it answers clients now. A server that stopped working since, with no client activity to show it, still passes the first step. The replacement then cannot join it, the rollout stops before the second pod with `ReplacementNotJoined` or `ReplacementIsolated`, and the lease files of the remaining pod stay where they are.
- Leases changed in a server's memory without a row in its file (a failed write, a full volume) are not seen.
- Dates are taken as the servers wrote them. A lease written while both servers' clocks were ahead looks newer than it is once the clocks have been corrected and that time has passed.
- A pair without an unexpired lease in common has nothing to show, and waits for a client.
- A lease given out after the files were read and before the pod is deleted, in the second or so between, relies on Kea's own replication to the pod that stays.

### Changes the peers must make together

A change of the HA listener port, the peer URLs, the mode or the TLS settings cannot be rolled out one pod at a time: the two revisions cannot talk to each other. The operator refuses it with `PeerSettingsChanged`. To make such a change:

1. Export the leases from one pod as described in [Preserving memfile leases](#preserving-memfile-leases).
2. Approve this rollout without lease protection. The condition's message gives the exact value, which names the pod template it applies to:

   ```bash
   kubectl annotate kd4 <name> -n <namespace> --overwrite kea.openshift.io/approve-lease-loss=<value from the message>
   ```

3. The pods are then replaced as in a plain rolling update. Import the leases into each new pod as soon as it runs.

The approval covers that one pod template. Any later change is protected again; remove the annotation when the rollout is done.

### Limits

- **Order.** A StatefulSet replaces pods from the highest ordinal down. When pod 0 is broken and pod 1 holds the leases, a new template cannot reach pod 0 without replacing pod 1 first, and the operator will not clear pod 1. Delete pod 0 to restart it with the template it has, or approve the rollout after exporting the leases.
- **Pods started by an earlier operator** do not record their peer settings in an annotation. The operator reads them from the configuration each such pod runs with. A peer change that comes together with the upgrade is refused at the first pod with `LeaseHolderNotConfirmed`, not up front with `PeerSettingsChanged`.
- **The lease count compares numbers, not records,** for pods of the current release. It catches a replacement that joined without fetching; it does not prove that two equal counts are the same leases. For pods of an earlier release the operator compares the leases themselves; see [Pods of an earlier release](#pods-of-an-earlier-release).
- **`RolloutBlocked` needs the operator to exec into the pods.** Where that is denied, nothing can be read, no pod is cleared, and the condition says so.

## Changing between standalone and HA

A standalone server runs as a Deployment and an HA server as a StatefulSet. Adding or removing `high-availability` on an existing CR would start the new workload next to the old one, and both would answer DHCP requests for the same pool. The operator therefore refuses the change in place and never writes or scales anything for it. The running workload keeps serving unchanged, and an umbrella `KeaServer` reports the child as not ready.

The operator validates the requested (target) configuration before it reports anything about the mode change:

| CR status | Meaning | What to do |
|-----------|---------|------------|
| `ConfigurationValid=False` | The target does not render (for example invalid DDNS settings or duplicate HA peer names) | Fix the spec. Do not delete anything. |
| `Degraded=True`, reason `CredentialsUnavailable` | A Secret or key the target references is missing | Create it. Do not delete anything. |
| `Degraded=True`, reason `ModeChangeRequiresMigration`, and `ConfigurationValid=True` | The target renders and its credentials exist | You can migrate as below. |

This check covers what the operator can see. It cannot prove the new pods will start: network attachment, database reachability and Kea's own runtime checks are only exercised when they run. Plan for the [recovery](#if-the-target-does-not-start) path below.

To change the mode during a maintenance window:

1. Apply the target spec to the CR (or to the umbrella `KeaServer`). Wait for `ModeChangeRequiresMigration` with `ConfigurationValid=True`, as in the table above.
2. Lease state. With a MySQL or PostgreSQL lease database, the new servers read the same leases and nothing else is needed. With memfile, leases live in each pod's `emptyDir`. Export them immediately before the next step, as described in [Preserving memfile leases](#preserving-memfile-leases). Do not start the target with an empty lease file: Kea would hand out addresses that clients still hold.
3. Delete the old workload with foreground cascading deletion. The object stays, and the operator keeps refusing the change, until its pods are gone, so the old and new servers never run at the same time:

   ```bash
   # standalone -> HA: the old workload is the Deployment
   kubectl delete deployment <cr-name>-dhcp4 -n <namespace> --cascade=foreground --wait=true
   # HA -> standalone: the old workload is the StatefulSet
   kubectl delete statefulset <cr-name>-dhcp4 -n <namespace> --cascade=foreground --wait=true
   ```

4. The deletion triggers a reconcile, which creates the new workload and clears the condition. With memfile leases, import the exported leases into every new pod as soon as it is running.
5. Verify that a client from before the migration renews and keeps its address, and that a new client gets a different one, as in [Step 5](#step-5-test-dhcp-lease-acquisition).

### Upgrading the operator with memfile leases

When an operator release changes how HA pods are rendered, the StatefulSet rolls both peers. The operator does not start that on its own for memfile workloads: it keeps their existing pod template and reports `RestartPending=True`; see [Operator upgrades and memfile leases](crds.md#operator-upgrades-and-memfile-leases).

From template revision 6 on, the operator steps the rolling update of a DHCPv4 pair: it replaces one peer and clears the other only when the new peer serves with it and holds the leases; see [Rolling updates of an HA pair](#rolling-updates-of-an-ha-pair). That also holds for the update that moves a pair to revision 6, which starts once you approve the restart. The pods of the earlier revision have no probe control socket, so the operator cannot ask them for their HA state or their leases. It reads their lease files instead and replaces a pod only when the files show that the other holds every lease; see [Pods of an earlier release](#pods-of-an-earlier-release). When they do not show it, the rollout waits with `RolloutBlocked=True` (`LeaseHolderNotConfirmed`) and both pods keep serving. Then, as for every template change before revision 6, export the leases from one peer, approve the rollout with the annotation the condition names, and import them into each new pod as described in [Preserving memfile leases](#preserving-memfile-leases). DHCPv6 servers are not stepped: they rely on [the readiness of an HA server](health.md#readiness-of-an-ha-server).

### If the target does not start

Roll back the same way in reverse: revert the spec to the original mode, wait for `ModeChangeRequiresMigration`, then delete the new workload with foreground deletion. The operator recreates the original workload. With memfile leases, export from the new pods first if they served any clients, and import into the recreated pods, together with the export taken before the migration.

### Preserving memfile leases

Kea reads its memfile lease file at startup. Leases can be carried across a pod replacement by exporting the lease rows from the old pods and appending them to the new pods' lease file, then restarting Kea inside the pod. Restarting the process, not the pod, keeps the pod's `emptyDir`. This needs `persist` left at its default (`true`). The commands below assume the default lease file path; use the path from `lease-database.name` if you set one, and `dhcp6` and `kea-leases6.csv` for DHCPv6.

Export from one old pod immediately before deleting the old workload. For HA, either peer holds the full set:

```bash
kubectl exec -n <namespace> <old-pod> -c dhcp4 -- sh -c \
  'cd /var/lib/kea && for f in kea-leases4.csv.completed kea-leases4.csv.1 kea-leases4.csv.2 kea-leases4.csv; do [ -f "$f" ] && tail -n +2 "$f"; done' \
  > leases4.rows
```

The loop includes the files Kea's lease file cleanup keeps, in the order Kea loads them, and drops each header line.

Import into each new pod as soon as it is running, then restart Kea in it. For HA, do one peer at a time and wait until it is back in `LOAD-BALANCING` (or `HOT-STANDBY`) before the next:

```bash
kubectl exec -i -n <namespace> <new-pod> -c dhcp4 -- sh -c 'cat >> /var/lib/kea/kea-leases4.csv' < leases4.rows
kubectl exec -n <namespace> <new-pod> -c dhcp4 -- sh -c 'kill -TERM $(pidof kea-dhcp4)'
```

Kubernetes restarts the container in the same pod, and Kea loads the imported leases. Rows are applied in file order, so an imported lease replaces anything the new server allocated for the same address in the seconds before the import. Keep that window short. A client whose address was reassigned in it gets a NAK at its next renewal and requests a new address.

---

## Appendix A: HA with MySQL Backend (Percona XtraDB)

For production deployments, a MySQL-backed lease database provides persistent, replicated lease storage. This section uses the **Percona XtraDB Cluster Operator** to deploy a 3-node MySQL cluster.

### A.1 Install the Percona XtraDB Cluster Operator

```bash
# Create a namespace for the database
kubectl create namespace pxc

# Install the Percona operator (check https://docs.percona.com for the latest version)
kubectl apply -f https://raw.githubusercontent.com/percona/percona-xtradb-cluster-operator/v1.16.1/deploy/bundle.yaml -n pxc
```

Wait for the operator pod:

```bash
kubectl get pods -n pxc -l app.kubernetes.io/name=percona-xtradb-cluster-operator
```

### A.2 Create the Kea Database Secret

Create a Secret with the database credentials that both Percona and Kea will use:

```bash
kubectl create secret generic kea-db-credentials \
  -n kea-system \
  --from-literal=username=kea \
  --from-literal=password='<your-secure-password>'
```

### A.3 Deploy the Percona XtraDB Cluster

Create a PerconaXtraDBCluster CR. This is a minimal configuration — adjust sizing for production:

```yaml
apiVersion: pxc.percona.com/v1
kind: PerconaXtraDBCluster
metadata:
  name: kea-db
  namespace: pxc
spec:
  crVersion: "1.16.1"
  secretsName: kea-db-secrets

  pxc:
    size: 3
    image: percona/percona-xtradb-cluster:8.0.36-28.1
    resources:
      requests:
        memory: 512Mi
        cpu: 300m
    volumeSpec:
      persistentVolumeClaim:
        resources:
          requests:
            storage: 5Gi

  haproxy:
    enabled: true
    size: 2
    image: percona/percona-xtradb-cluster-operator:1.16.1-haproxy
    resources:
      requests:
        memory: 256Mi
        cpu: 200m
```

> **Note:** The Percona operator creates its own Secret named `<cluster>-secrets` with auto-generated passwords. You'll need to extract the `root` password to create the Kea database and user.

```bash
kubectl apply -f percona-xtradb-cluster.yaml -n pxc
```

Wait for all pods to be ready (this can take several minutes):

```bash
kubectl get pods -n pxc -l app.kubernetes.io/instance=kea-db -w
```

Expected (3 PXC nodes + 2 HAProxy):

```
kea-db-haproxy-0   2/2     Running   0          3m
kea-db-haproxy-1   2/2     Running   0          3m
kea-db-pxc-0       3/3     Running   0          5m
kea-db-pxc-1       3/3     Running   0          4m
kea-db-pxc-2       3/3     Running   0          3m
```

### A.4 Create the Kea Database

Connect to the MySQL cluster and create the `kea` database and user:

```bash
# Get the root password
ROOT_PWD=$(kubectl get secret kea-db-secrets -n pxc -o jsonpath='{.data.root}' | base64 -d)

# Connect via HAProxy
kubectl exec -n pxc -it kea-db-pxc-0 -c pxc -- \
  mysql -u root -p"${ROOT_PWD}" -e "
    CREATE DATABASE IF NOT EXISTS kea;
    CREATE USER IF NOT EXISTS 'kea'@'%' IDENTIFIED BY '<your-secure-password>';
    GRANT ALL PRIVILEGES ON kea.* TO 'kea'@'%';
    FLUSH PRIVILEGES;
  "
```

> **Important:** Kea automatically initializes the lease database schema on first connection. You do not need to manually create tables.

### A.5 Deploy the HA Server with MySQL

The MySQL endpoint is the HAProxy service: `kea-db-haproxy.pxc.svc.cluster.local:3306`.

```yaml
apiVersion: kea.openshift.io/v1alpha1
kind: KeaDhcp4Server
metadata:
  name: dhcp4-ha
  namespace: kea-system
spec:
  replicas: 2

  interfaces-config:
    interfaces: ["eth0"]

  subnet4:
    - id: 1
      subnet: "192.168.1.0/24"
      pools:
        - pool: "192.168.1.100 - 192.168.1.200"
      option-data:
        - name: routers
          data: "192.168.1.1"
        - name: domain-name-servers
          data: "8.8.8.8, 8.8.4.4"

  # MySQL lease database via Percona XtraDB HAProxy
  lease-database:
    type: mysql
    host: "kea-db-haproxy.pxc.svc.cluster.local"
    port: 3306
    name: kea
    credentialsSecretRef:
      name: kea-db-credentials    # Secret with keys: username, password
    connect-timeout: 10
    max-reconnect-tries: 5
    reconnect-wait-time: 2000
    on-fail: serve-retry-continue
    retry-on-startup: true

  control-socket:
    socket-type: http
    socket-port: 8000

  valid-lifetime: 43200
  renew-timer: 21600
  rebind-timer: 32400

  high-availability:
    this-server-name: server1
    mode: load-balancing
    heartbeat-delay: 10000
    max-response-delay: 60000
    max-ack-delay: 10000
    max-unacked-clients: 10
    peers:
      - name: server1
        role: primary
        auto-failover: true
      - name: server2
        role: secondary
        auto-failover: true

  loggers:
    - name: kea-dhcp4
      severity: INFO
      output-options:
        - output: stdout
```

#### Verify MySQL Connectivity

After the pods start, check the logs for database initialization:

```bash
kubectl logs -n kea-system dhcp4-ha-dhcp4-0 -c dhcp4 | grep -i "mysql\|database"
```

You should see Kea initializing the schema and connecting successfully.

### A.6 Cleaning Up Percona

To remove the Percona cluster:

```bash
kubectl delete perconaxtradbcluster kea-db -n pxc
kubectl delete pvc -l app.kubernetes.io/instance=kea-db -n pxc
kubectl delete -f https://raw.githubusercontent.com/percona/percona-xtradb-cluster-operator/v1.16.1/deploy/bundle.yaml -n pxc
kubectl delete namespace pxc
```

---

## Appendix B: HA on a Secondary Network (NAD)

On OpenShift with OVN-Kubernetes, you can run DHCP on a secondary VLAN network using a `ClusterUserDefinedNetwork` and `NetworkAttachmentDefinition`. This is typical for bare-metal or edge deployments where DHCP must serve a specific L2 segment.

### B.1 Create the Cluster User-Defined Network

```yaml
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: dhcp
spec:
  namespaceSelector:
    matchExpressions:
      - key: dhcp_test
        operator: Exists
  network:
    localnet:
      ipam:
        mode: Disabled
      mtu: 1500
      physicalNetworkName: vmtrunk
      role: Secondary
      vlan:
        access:
          id: 500
        mode: Access
    topology: Localnet
    ipam:
      mode: Disabled
```

```bash
kubectl apply -f cudn-dhcp.yaml
```

### B.2 Label the Namespace

The CUDN's `namespaceSelector` requires a label. Label `kea-system` so OVN-Kubernetes creates the NAD there:

```bash
kubectl label namespace kea-system dhcp_test=true
```

This causes OVN-Kubernetes to create a `NetworkAttachmentDefinition` named `dhcp` in the namespace automatically.

> **Note:** The operator auto-creates `kea-system` and applies the SCC on startup. No manual SCC setup is needed when deploying to `kea-system`.

### B.3 Deploy the HA Server on NAD

```yaml
apiVersion: kea.openshift.io/v1alpha1
kind: KeaDhcp4Server
metadata:
  name: dhcp4-ha
  namespace: kea-system
spec:
  replicas: 2

  interfaces-config:
    interfaces: ["net1"]           # NAD interface (not eth0)
    dhcp-socket-type: raw          # Required for L2 DHCP on secondary networks

  subnet4:
    - id: 1
      subnet: "10.200.0.0/24"
      pools:
        - pool: "10.200.0.10 - 10.200.0.200"

  control-socket:
    socket-type: http
    socket-port: 8000

  high-availability:
    this-server-name: server1
    mode: load-balancing
    peers:
      - name: server1
        role: primary
        address: "10.200.0.5"     # Static IP for primary (in subnet, outside pool)
      - name: server2
        role: secondary
        address: "10.200.0.6"     # Static IP for secondary (in subnet, outside pool)

  placement:
    podAnnotations:
      k8s.v1.cni.cncf.io/networks: dhcp    # NAD name

  container:
    imagePullPolicy: Always
```

The operator detects `net1` as a NAD interface (anything that isn't `eth0`, `lo`, or `*`) and assigns IPs to each peer pod. You can specify static addresses using the `address` field on each peer (recommended — choose IPs in the subnet but outside the DHCP pool). If omitted, the operator auto-assigns IPs based on the pod ordinal (subnet base + ordinal + 2).

> **Note:** The operator automatically injects **pod anti-affinity** so the primary and secondary pods land on different nodes (soft constraint).

In the example above:
- Pod 0 (server1/primary): `10.200.0.5/24`
- Pod 1 (server2/secondary): `10.200.0.6/24`

### B.5 Verify NAD IPs

```bash
kubectl exec -n kea-system dhcp4-ha-dhcp4-0 -c dhcp4 -- ip addr show net1
```

```
3: net1@if1013: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500
    inet 10.200.0.5/24 scope global net1
```

You can also verify that the pods are scheduled on different nodes:

```bash
kubectl get pods -n kea-system -l app.kubernetes.io/instance=dhcp4-ha -o wide
```

### B.6 Test DHCP from a Client Pod

Create a client pod attached to the same NAD. The client can be in `kea-system` or any other namespace with the `dhcp_test` label:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: dhcp-client
  namespace: kea-system
  annotations:
    k8s.v1.cni.cncf.io/networks: dhcp
spec:
  containers:
    - name: client
      image: busybox:1.37
      command: ["sleep", "infinity"]
```

Run `udhcpc` (no special capabilities needed — DHCP client pods on a NAD use standard UDP broadcast sockets):

```bash
kubectl exec -n kea-system dhcp-client -- sh -c '
cat > /tmp/udhcpc.sh << "SCRIPT"
#!/bin/sh
case "$1" in
  bound|renew)
    ip addr flush dev $interface
    ip addr add $ip/$mask dev $interface
    ;;
esac
SCRIPT
chmod +x /tmp/udhcpc.sh
udhcpc -i net1 -n -q -t 5 -s /tmp/udhcpc.sh
ip addr show net1'
```

Expected output:

```
udhcpc: broadcasting select for 10.200.0.10, server 10.200.0.2
udhcpc: lease of 10.200.0.10 obtained from 10.200.0.2, lease time 4000
3: net1: <BROADCAST,MULTICAST,UP,LOWER_UP>
    inet 10.200.0.10/24 scope global net1
```

---

## Troubleshooting

### Pods stuck in `Init:0/1`

The init container is waiting for DNS resolution of peer hostnames. Check its logs:

```bash
kubectl logs -n <namespace> <pod-name> -c config-selector
```

Common causes:
- The headless Service doesn't exist yet (operator didn't reconcile it)
- DNS is slow in the cluster — the init container retries 15 times with 2-second intervals

### `Failed to convert string to address`

Kea's HA hook uses `inet_pton()` which requires numeric IP addresses, not DNS hostnames. This means the init container's DNS resolution failed. Check:

```bash
kubectl logs -n <namespace> <pod-name> -c config-selector | grep "WARNING"
```

If you see `WARNING: Could not resolve`, the peer hostname couldn't be resolved. Verify the headless Service exists:

```bash
kubectl get svc -n <namespace> -l app.kubernetes.io/instance=<cr-name>
```

### `standby servers not allowed in the load balancing configuration`

Load-balancing mode requires `primary` and `secondary` roles. The `standby` role is only valid for `hot-standby` mode.

| Mode | Valid Roles |
|------|-------------|
| `load-balancing` | `primary`, `secondary`, `backup` |
| `hot-standby` | `primary`, `standby`, `backup` |

### `bind: Address in use` on port 8000

The control socket and the HA listener are trying to bind the same address
and port. Kea binds the HA listener to this server's peer URL (the pod IP)
on `high-availability.http-listener-port`, or on `control-socket.socket-port`
when that is unset. An HTTP control socket on that port collides on
`0.0.0.0`, `::` or the pod IP. The operator reports those cases as
`ConfigurationValid=False` before deploying them; a pod can still hit this
with peer URLs or addresses set by hand. Either leave `socket-address` unset
(loopback), or give the HA listener its own port:

```yaml
control-socket:
  socket-type: http
  socket-address: 0.0.0.0
  socket-port: 8001
high-availability:
  http-listener-port: 8000
```

### Kea pod has no IPv4 on the NAD interface

If the NAD has IPAM disabled, the operator assigns IPs automatically only when it detects a NAD interface (not `eth0`/`lo`/`*`) in `interfaces-config.interfaces`. Verify:

```bash
kubectl exec <pod> -c dhcp4 -- ip addr show net1
```

If no `inet` address appears, check:
1. The `interfaces-config.interfaces` contains the NAD interface name (e.g., `net1`)
2. At least one entry exists in `subnet4`

### `udhcpc: no lease, failing`

The DHCP client can't reach the server. Check:
1. Client pod is on the same L2 network (same NAD annotation)
2. Kea pod has an IP on the DHCP interface
3. Kea is listening on the correct interface (check `interfaces-config`)

### HA peers stuck in `WAITING` state

Both peers are started but can't reach each other. Verify:
1. HTTP control socket port is reachable between pods
2. Peer URLs in the config point to the correct addresses (check init container DNS resolution logs)
3. No network policies blocking inter-pod traffic on the control socket port

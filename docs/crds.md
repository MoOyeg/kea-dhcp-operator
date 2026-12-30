# Custom Resource Definitions

The operator defines five CRDs under the `kea.openshift.io/v1alpha1` API group. Four manage individual Kea daemons, and one is an umbrella resource that can deploy any combination of them.

## KeaDhcp4Server (kd4)

Manages a **Kea DHCPv4 server** (`kea-dhcp4` daemon).

### What It Does

- Renders a `kea-dhcp4.conf` JSON configuration from the CRD spec
- Creates a Deployment running the `kea-dhcp4` daemon
- Stores configuration in a ConfigMap mounted at `/etc/kea/`
- Optionally creates a Service for HTTP control socket access
- When `high-availability` is specified, automatically injects the HA and lease_cmds hook libraries

### Key Spec Fields

**Required:**
- `interfaces-config.interfaces` — network interfaces to listen on (e.g., `["eth0"]`)

**Network Configuration:**
- `subnet4[]` — IPv4 subnets with address pools, DHCP options, and host reservations
- `shared-networks[]` — groups of subnets sharing common settings
- `option-data[]` — global DHCP options (routers, DNS servers, domain name, etc.)
- `option-def[]` — custom option type definitions
- `client-classes[]` — classification rules with boolean expressions

**Lease Storage:**
- `lease-database` — backend: `memfile` (default, CSV file), `mysql`, or `postgresql`
- `hosts-database` / `hosts-databases` — reservation data sources

**Timers:**
- `valid-lifetime` — how long leases are valid (seconds, default: 4000)
- `renew-timer` — when clients should start renewal (T1)
- `rebind-timer` — when clients should start rebinding (T2)

**Advanced:**
- `hooks-libraries[]` — Kea hook libraries with arbitrary JSON parameters
- `control-socket` — management socket (unix or http)
- `loggers[]` — logging configuration
- `high-availability` — HA configuration (see below)
- `multi-threading` — thread pool and packet queue settings
- DHCP-DDNS connectivity (`dhcp-ddns`) and inheritable DDNS behavior
  (`ddns-send-updates`, `ddns-override-client-update`, conflict resolution,
  TTL, hostname sanitization, etc.) at global, shared-network, subnet, and
  address-pool scope
- PXE boot parameters (`next-server`, `boot-file-name`)

**Deployment:**
- `container.image` — override the default per-component Kea container image (defaults: `kea-dhcp4`, `kea-dhcp6`, `kea-dhcp-ddns` from `docker.cloudsmith.io/isc/docker/`). `KeaControlAgent` has no default and requires it.
- `replicas` — number of pods (set to 2 for HA)
- `hostNetwork` — enable host networking for direct L2 access
- `placement` — nodeSelector, tolerations, affinity

### Status

| Field | Description |
|-------|-------------|
| `phase` | `Pending`, `Progressing`, `Running`, or `Error` |
| `readyReplicas` | Number of ready pods |
| `configHash` | SHA-256 hash of the rendered configuration |
| `configMapRef` | Name of the ConfigMap that holds the configuration rendered from the current spec, with placeholders instead of credentials. For a standalone DHCPv4 server and for a DHCPv6 server this is a [revision-specific](#configuration-objects) name. A DHCPv4 server with high availability has one ConfigMap per pod and no ConfigMap of this name: the value is the prefix `<cr>-dhcp4`, and the ConfigMap of a pod is `<configMapRef>-<ordinal>-<config revision>`, where the config revision is the first 10 characters of `configHash` |
| `conditions` | `Ready`, `ConfigurationValid`, `Progressing`, and `Degraded` when something blocks the requested configuration. A DHCPv4 HA pair with leases in its pods also has `RolloutBlocked`, which a `KeaDhcp6Server` never has; see [Rolling updates of an HA pair](ha.md#rolling-updates-of-an-ha-pair) |

When the spec cannot be rendered or run, `ConfigurationValid=False` names the
reason (`RenderError` and, for `KeaControlAgent`, `ImageRequired` or
`UnsupportedControlSocket`) and `Ready=False` has reason
`ConfigurationInvalid`, so anything that watches `Ready` sees the problem.
Pods from an earlier configuration may still be running and serving; `Ready`
describes the resource against its current spec. Once the spec is valid
again, `Ready` follows the workload's ready replicas as usual.

The Warning event for such a problem (`ConfigRenderError`, or
`ImageRequired` / `UnsupportedControlSocket` for `KeaControlAgent`) is sent
when the problem appears or changes, not on every retry; the stored
`ConfigurationValid` condition carries it in between. The operator still
retries a render error with backoff. If the status cannot be written, the
next retry sends the event again.

`Degraded=True` carries one of these reasons:

| Reason | Meaning |
|--------|---------|
| `ConfigApplyError` | The configuration is valid but a ConfigMap write failed; the workload keeps the last applied configuration and the reconcile retries |
| `ModeChangeRequiresMigration` | `high-availability` was added or removed on a running server; see [Changing between standalone and HA](ha.md#changing-between-standalone-and-ha) |
| `CredentialsUnavailable` | A referenced credential Secret or key does not exist; the running pods are left alone until it does |

### HTTP control socket and its Service

With `control-socket.socket-type: http`, the operator creates a ClusterIP
Service `<name>-dhcp4` on `socket-port` (`<name>-dhcp6` for
`KeaDhcp6Server`). The socket accepts every Kea command, including
configuration changes, and the CRDs don't expose its authentication or TLS
yet. Keep it on loopback (the default `socket-address`, `127.0.0.1`) unless
clients outside the pod need it. If they do, listen on `0.0.0.0` and allow
only those clients with a NetworkPolicy.

A NetworkPolicy that selects the Kea pods isolates **all** their ingress on
the pod network, not only the control port. List every other port the pods
serve there too, or you cut them off. That includes DHCP itself when clients
or relays reach Kea over the pod network: add a rule for UDP 67 (DHCPv4) or
UDP 547 (DHCPv6) from the relays' addresses. DHCP served on a NAD (secondary
network) is outside Kubernetes NetworkPolicy; on OpenShift it is filtered by
MultiNetworkPolicy instead, if that is enabled and a policy selects the NAD.
Either way, check enforcement on the path your DHCP traffic actually takes:
a client still gets a lease once the policy is in place.
Example for a `KeaDhcp4Server` named `dhcp4-example` in `kea-system`, with
the control socket on port 8001, the HA listener on 8000 and the Stork agent
enabled:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: dhcp4-example-ingress
  namespace: kea-system
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/instance: dhcp4-example
      app.kubernetes.io/component: dhcp4
  policyTypes: [Ingress]
  ingress:
  # Kea control API: only the named clients.
  - ports:
    - {protocol: TCP, port: 8001}
    from:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: netops
      podSelector:
        matchLabels:
          kea-api-client: "true"
  # HA servers only: the peers' listener (http-listener-port, 8000 here),
  # from the other pods of the same server.
  - ports:
    - {protocol: TCP, port: 8000}
    from:
    - podSelector:
        matchLabels:
          app.kubernetes.io/instance: dhcp4-example
          app.kubernetes.io/component: dhcp4
  # Stork agent: the Stork server (KeaStorkServer) in this namespace.
  - ports:
    - {protocol: TCP, port: 8080}
    from:
    - podSelector:
        matchLabels:
          app.kubernetes.io/component: stork-server
  # Stork Prometheus exporter: OpenShift user-workload monitoring, and the
  # router, for the <name>-dhcp4-stork metrics Route the operator creates on
  # OpenShift (without it the Route answers 503).
  - ports:
    - {protocol: TCP, port: 9547}
    from:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: openshift-user-workload-monitoring
    - namespaceSelector:
        matchLabels:
          policy-group.network.openshift.io/ingress: ""
```

The `namespaceSelector` and `podSelector` sit in one `from` entry, so a
client must match both. Check the policy from both sides before you rely on
it: a request from an allowed client gets a Kea response, one from any other
pod times out, DHCP clients still get leases, and an HA pair still reports
`load-balancing`.

```bash
# allowed: a pod labelled kea-api-client=true in netops
oc -n netops run kea-api-ok --rm -it --restart=Never --labels=kea-api-client=true \
  --image=registry.access.redhat.com/ubi9/ubi-minimal -- \
  curl -s -m 5 -H 'Content-Type: application/json' -d '{"command":"version-get"}' \
  http://dhcp4-example-dhcp4.kea-system.svc:8001/
# denied: the same request without the label
oc -n netops run kea-api-denied --rm -it --restart=Never \
  --image=registry.access.redhat.com/ubi9/ubi-minimal -- \
  curl -s -m 5 -H 'Content-Type: application/json' -d '{"command":"version-get"}' \
  http://dhcp4-example-dhcp4.kea-system.svc:8001/ || echo denied
```

### Lease storage

With memfile leases (no `lease-database`, or `type: memfile`), Kea keeps its lease file under `/var/lib/kea`. `leaseStorage` chooses the volume behind that directory:

| `leaseStorage.type` | Volume | Applies to |
|---------------------|--------|------------|
| `Ephemeral` (default) | `emptyDir`, removed with the pod: leases are lost when a pod is replaced | Any server |
| `ExistingClaim` | The PersistentVolumeClaim named in `claimName`, which you create and own; the operator never modifies or deletes it | Standalone servers with one replica (also KeaDhcp6Server) |
| `ClaimTemplate` | One claim per HA peer (`kea-leases-<cr>-dhcp4-<ordinal>`), sized by `size` (default `1Gi`) with `storageClassName` (default: the cluster default); the claims are retained when the CR is deleted or scaled down | HA KeaDhcp4Server |

```yaml
spec:
  leaseStorage:
    type: ClaimTemplate
    size: 1Gi
```

A standalone server on a claim uses the `Recreate` update strategy, so two pods never write the lease file at once; expect a short interruption on every rollout. The operator rejects durable storage together with a MySQL or PostgreSQL lease database (leases already live outside the pods), with `persist: false`, or with a `lease-database.name` outside `/var/lib/kea`.

The `LeasesDurable` condition reports where leases live: `True` with reason `DatabaseBackend` or `PersistentVolume`, `False` with `EmptyDir` or `InMemory`. Durable memfile leases survive restarts, so credential rotations and operator upgrades roll their pods without asking for approval.

A StatefulSet cannot change its claims in place. Changing `leaseStorage` on a running HA server, including from `Ephemeral` to `ClaimTemplate`, is refused with `Degraded=True`, reason `StorageChangeRequiresMigration`, and the running workload is left alone. To apply it, export the leases ([Preserving memfile leases](ha.md#preserving-memfile-leases)), delete the StatefulSet with `kubectl delete statefulset <cr>-dhcp4 --cascade=foreground --wait=true`, and import the leases into the new pods. Upgrading the operator keeps existing servers on `Ephemeral`; nothing moves to a claim unless you ask for it.

### Credential Secrets and rotation

Database credentials (`lease-database`, `hosts-database`, each `hosts-databases` entry), Control Agent client passwords and DDNS TSIG secrets are read by the operator and rendered into the Kea configuration, which it stores in an operator-owned Secret (see [Configuration objects](#configuration-objects) for its name). The pods mount that Secret read-only where the configuration lives; nothing is substituted at startup, so every character of a credential reaches Kea unchanged. A ConfigMap keeps the same configuration with placeholders instead of credentials, for inspection. Anyone who can read Secrets in the namespace can read the configuration Secret, which is the same audience that can read the credential Secrets themselves.

Kea reads its configuration when it starts. The operator watches every Secret these fields reference, including ones marked `optional`, and tracks a credentials revision derived from the Secrets' names, UIDs and resource versions, never from their data. Any update to a referenced Secret counts, including a metadata-only one, and so does deleting and recreating it. An optional Secret that does not exist is allowed and tracked as absent.

A new revision only reaches Kea when the pods restart, and a restart discards whatever the pods keep in pod-local storage. The operator therefore applies it as follows:

| Configuration | What happens when a referenced Secret changes |
|---------------|----------------------------------------------|
| `lease-database` is MySQL or PostgreSQL | The pods roll once and read the new value. A standalone server restarts once. |
| Control Agent, DDNS | The pods roll once; they keep no leases. |
| Memfile leases (no `lease-database`, or `type: memfile`), standalone or HA | The pods are **not** restarted, because their lease files live in an `emptyDir` and a restart would let Kea hand out addresses that are still in use. The CR reports `CredentialsRolloutPending=True` naming the new revision. The pods keep the previous credentials until the next configuration change restarts them anyway, or until you approve that revision. That holds across container restarts and pod replacements too: the configuration Secret the pods mount is the one rendered from the previous credentials, and the operator does not change it. Keep the previous credentials valid in the database until the rollout is applied. Meanwhile `ConfigurationApplied` is `False` with the reason `CredentialsRolloutPending`, and `Ready` stays `True`. |

To apply a held revision immediately and accept losing the memfile leases, copy the revision from the condition message:

```bash
kubectl annotate kd4 <name> -n <namespace> --overwrite \
  kea.openshift.io/approve-credential-rollout=<revision>
```

An approval covers only the revision it names; a later rotation is held again. To keep leases across the restart, export and import them as described in [Preserving memfile leases](ha.md#preserving-memfile-leases).

### Configuration objects

The DHCPv4 and DHCPv6 servers keep their rendered configuration in objects named after what is in them, so a pod only ever reads the configuration its pod template names:

| Object | Standalone, and every DHCPv6 server | DHCPv4 with HA (one per ordinal) |
|--------|-------------------------------------|----------------------------------|
| ConfigMap, placeholders instead of credentials | `<cr>-<component>-<config revision>` | `<cr>-<component>-<ordinal>-<config revision>` |
| Secret, credentials rendered in (only when credentials are referenced) | `<cr>-<component>-config-<config revision>-<credentials revision>` | `<cr>-<component>-config-<ordinal>-<config revision>-<credentials revision>` |

The config revision is the first 10 characters of `status.configHash`; the credentials revision is the start of the revision described above. The operator writes the objects of the revisions it renders now and never changes any other, so a pod whose restart is held back (the two sections around this one) finds the same file after a container restart or a pod replacement as on its first start.

Objects are removed by reference, not by age. The operator keeps:

- What the Deployment or StatefulSet pod template mounts.
- What any pod of the server mounts, including one that is terminating.
- Everything, for as long as a rollout is in progress. Until the rollout finishes, Kubernetes can still create pods from the revision being replaced: a Deployment keeps the old ReplicaSet until the new pod is available, and a StatefulSet recreates a pod the rolling update has not reached from its current revision. If the new pods never become ready, the objects of the old revision stay for as long as that lasts.
- The configuration rendered now, even when nothing mounts it yet because a restart is held back.
- The previous configuration revision, recorded on the Deployment or StatefulSet as `kea.openshift.io/previous-config-revision`.

It removes the rest once the rollout has finished. That includes the Secret rendered from credentials that were rotated out: it is removed as soon as no pod mounts it, so a retired credential does not stay in the namespace.

**Rolling back.** The operator owns the pod template, so roll back by changing the resource, not the workload: a `kubectl rollout undo` on the Deployment or StatefulSet is replaced by the operator's template on the next reconcile.

- Revert the spec to roll back a configuration change. The names are derived from the content, so the same spec gives the same objects again.
- Change the referenced Secret back to roll back a credential. This is a new credentials revision, and it is rendered into a new Secret.
- Earlier revisions in the workload's history (old ReplicaSets and ControllerRevisions) are not kept startable beyond the previous configuration revision, and not at all across a credential rotation.

**Downgrading the operator.** v0.0.40 and earlier write the fixed names below and render a pod template that mounts them, so after a downgrade every DHCP workload that runs the revision 6 template restarts onto fixed-name objects. That includes memfile workloads, because the older release renders the configuration without the probe socket and sees a configuration change; preserve their leases first. Workloads still held on an earlier template are not restarted. The revision-specific objects stay behind unused; they belong to the resource and are deleted with it, or cleaned up after the next upgrade.

Workloads created by v0.0.40 or earlier mount fixed-name objects (`<cr>-<component>`, `<cr>-<component>-config`). They move to the names above when their pods next restart for the new pod template. While their template is held (`RestartPending=True`), the operator leaves those fixed-name objects exactly as the earlier release wrote them and stages the current configuration next to them; if you edit them yourself, the operator does not put them back, and the pods' next start reads what you left. They are removed once nothing mounts them. The Control Agent and DHCP-DDNS keep the fixed names.

The operator cannot write again what held pods mount: the objects of an earlier release, or a Secret rendered from credentials it no longer has. If such an object is deleted while a restart is held, the running pods keep serving, but a pod that is replaced cannot start. The operator does not end the hold by itself. `RestartPending` or `CredentialsRolloutPending` then carries the reason `HeldConfigurationMissing` and names the missing object, with a matching warning event; approve the restart the condition names to move the pods to objects that exist.

### Operator upgrades and memfile leases

An operator release can render the pod template differently, which restarts the pods. With memfile leases that restart can discard the leases: a standalone server always loses them, and an HA pair loses them when both peers are replaced before a new one has fetched them from an old one (see [Rolling updates of an HA pair](ha.md#rolling-updates-of-an-ha-pair)). The operator therefore keeps the existing pod template of such workloads after an upgrade and reports `RestartPending=True`, naming the new template revision. The new template is applied with the next spec or configuration change, when a database lease backend is used, or when you approve it:

```bash
kubectl annotate kd4 <name> -n <namespace> --overwrite kea.openshift.io/approve-restart=<revision>
```

Before approving, [preserve the leases](ha.md#preserving-memfile-leases) if they matter. Each workload records the template revision that rendered it in the `kea.openshift.io/template-revision` annotation on its Deployment or StatefulSet.

A workload last written by v0.0.35 or earlier has no record of the spec generation its template came from. If its spec changed while no operator reconciled it, the operator keeps the hold and reports `ConfigurationApplied=Unknown`; see [Held restarts](health.md).

**Template revision 5 (stale PID files).** Every Kea container now removes stale PID files from `/var/run/kea` before it starts Kea. Without that step, a container restarted inside the same pod (after a node reboot, an OOM kill, or any container restart) finds the previous Kea's PID file in the `emptyDir`, sees PID 1 "running", and exits with `DHCP4_ALREADY_RUNNING` on every start until the pod is deleted. On upgrade:

- Workloads with a database lease backend move to revision 5 at once. Their pods roll once.
- Memfile workloads keep their old template and report `RestartPending=True`, so they stay exposed to the crash loop until they move to revision 5. Approve the restart (after preserving the leases if they matter), or let the next spec or configuration change apply it. Until then, recover a pod that loops with `DHCP4_ALREADY_RUNNING` by deleting it.

**Template revision 6 (health probes).** The DHCPv4, DHCPv6 and DHCP-DDNS containers get startup, liveness and readiness probes, and the rendered configuration gains a loopback probe control socket; see [Health probes and status](health.md). Database-backed workloads roll once. Memfile workloads keep their template and report `RestartPending=True`; the configuration change from the probe socket alone does not restart them. Revision 6 also moves the DHCP servers to [revision-specific configuration objects](#configuration-objects), so held pods keep reading the configuration of the release that started them, without the probe socket, also after a container restart. The readiness probe of a server with high availability also waits until the server has joined its partner; see [Readiness of an HA server](health.md#readiness-of-an-ha-server). The operator steps the rolling update of a DHCPv4 HA pair whose leases live in its pods (DHCPv6 servers are not stepped): it replaces one peer and clears the other only when the new one serves with it and holds the leases, and reports `RolloutBlocked` when that does not happen; see [Rolling updates of an HA pair](ha.md#rolling-updates-of-an-ha-pair). The pods of such a pair record the HA settings they were started with in the `kea.openshift.io/ha-peer-settings` annotation. The update that moves a memfile DHCPv4 pair from an earlier revision to revision 6 is stepped on the earlier pods' lease files, because the operator cannot ask those pods what they hold; it needs the lease export and import only when the files do not show that every lease is kept. See [Pods of an earlier release](ha.md#pods-of-an-earlier-release).

Upgrading the operator never restarts pods to start tracking credentials: workloads created by an earlier release adopt their current revision, recorded on the Deployment or StatefulSet object, without a pod template change. A Secret rotated before the upgrade is therefore not detected until it changes again.

To rotate a database password: create the new credential in the database (MySQL can keep both passwords with `RETAIN CURRENT PASSWORD`), update the Secret, wait for the pods to roll or approve the pending revision, then revoke the old credential.

---

## KeaDhcp6Server (kd6)

Manages a **Kea DHCPv6 server** (`kea-dhcp6` daemon).

### What It Does

Same as KeaDhcp4Server but for IPv6. Renders `kea-dhcp6.conf`.

### Key Differences from DHCPv4

- `subnet6[]` instead of `subnet4[]`
- Address pools use IPv6 ranges (e.g., `"2001:db8:1::1 - 2001:db8:1::ffff"`)
- **Prefix Delegation** support via `pd-pools[]`:
  - `prefix` — delegated prefix (e.g., `"2001:db8:8::"`)
  - `prefix-len` — length of the prefix block
  - `delegated-len` — length of each delegated prefix
  - `excluded-prefix` / `excluded-prefix-len` — exclusions
- `preferred-lifetime` — IPv6-specific T_pref timer
- `rapid-commit` — enable 2-message exchange (Solicit → Reply)
- `interface-id` — relay-supplied interface identification

All other fields (database, hooks, HA, logging, container settings) are identical to DHCPv4.

---

## KeaControlAgent (kca)

> **Deprecated, and not functional as deployed.** ISC deprecated the Kea
> Control Agent in Kea 3.0, removed it in Kea 3.2, and publishes no Control
> Agent image, so `container.image` is required. Even with an image, the
> operator-managed agent runs in its own pod and cannot reach the daemons'
> control sockets. Use an HTTP `control-socket` on each daemon instead. See
> [control-agent.md](control-agent.md) for the upgrade notes and the
> migration checklist.

Manages the **Kea Control Agent** (`kea-ctrl-agent` daemon).

### What It Does

The Control Agent exposes a RESTful HTTP API and forwards commands to Kea
daemons over UNIX sockets. HA peers and the Stork agent do not use it, and
in this operator it runs in its own pod, which cannot reach the daemons'
sockets (see [control-agent.md](control-agent.md)).

The operator:
- Renders `kea-ctrl-agent.conf`
- Creates a Deployment running `kea-ctrl-agent`
- Always creates a Service exposing the HTTP port

### Key Spec Fields

**Image (required):**
- `container.image` — an image you build and maintain; there is no default

**HTTP Endpoint:**
- `http-host` — listen address (default: `"0.0.0.0"`)
- `http-port` — listen port (default: `8000`)

**TLS:**
- `tls.secretRef` — reference to a `kubernetes.io/tls` Secret
- `tls.certRequired` — whether client certificates are required

**Daemon Communication:**
- `control-sockets` — UNIX control sockets for each managed daemon (`socket-type: unix` only):
  - `dhcp4` — DHCPv4 server socket (e.g., `/var/run/kea/kea-dhcp4-ctrl.sock`)
  - `dhcp6` — DHCPv6 server socket
  - `d2` — DDNS server socket

**Authentication:**
- `authentication.type` — `"basic"` (only supported type)
- `authentication.realm` — auth realm
- `authentication.clients[]` — inline credentials (user/password)
- `authentication.credentialsSecretRef` — reference to a Secret with credentials

---

## KeaDhcpDdns (kdd)

Manages the **Kea DHCP-DDNS** server (`kea-dhcp-ddns`, also known as D2).

### What It Does

D2 performs dynamic DNS updates on behalf of the DHCP servers. When a DHCP lease is granted or released, the DHCP server sends a Name Change Request (NCR) to D2, which then updates the appropriate DNS server using RFC 2136 (DNS UPDATE) and optionally RFC 2845 (TSIG authentication).

The operator:
- Renders `kea-dhcp-ddns.conf`
- Creates a Deployment running `kea-dhcp-ddns`
- Optionally creates a UDP Service

### Key Spec Fields

**Listener:**
- `ip-address` — address to listen for NCR messages from DHCP servers (default: `"127.0.0.1"`)
- `port` — NCR listener port (default: `53001`)
- `ncr-protocol` — `"UDP"` (default) or `"TCP"`
- `ncr-format` — `"JSON"` (only supported format)
- `dns-server-timeout` — timeout for DNS operations in ms (default: `500`)

**TSIG Keys:**
- `tsig-keys[]` — keys for authenticated DNS updates:
  - `name` — key name
  - `algorithm` — `"HMAC-MD5"`, `"HMAC-SHA256"`, `"HMAC-SHA512"`
  - `secret` or `secretRef` — base64-encoded key material

**DNS Zones:**
- `forward-ddns.ddns-domains[]` — forward DNS zones to update:
  - `name` — zone name (e.g., `"example.org."`)
  - `key-name` — TSIG key to use
  - `dns-servers[]` — target DNS servers with `ip-address` and `port`
- `reverse-ddns.ddns-domains[]` — reverse DNS zones (same structure)

### Integration with DHCP Servers

DHCP servers must be configured to send NCR messages to D2:
- Set `dhcp-ddns.enable-updates: true`; configure the D2 address and port here
  when it does not use the Kea defaults (`127.0.0.1:53001`)
- A fixed `ddns-ttl` cannot be combined with `ddns-ttl-percent`, `ddns-ttl-min`
  or `ddns-ttl-max` at the same scope, and `ddns-ttl-percent` must be a positive
  number (`0` suppresses an inherited value); the operator rejects such specs
  at render time (`ConfigValid=False`) instead of letting Kea crash-loop. The
  deprecated boolean `ddns-use-conflict-resolution` is accepted at global scope
  only
- At shared-network, subnet and pool scope an explicit empty string for
  `ddns-generated-prefix`, `ddns-qualifying-suffix`, `hostname-char-set` or
  `hostname-char-replacement` overrides the inherited value (Kea: no prefix /
  suffix, no sanitization, drop invalid characters)
- Set `ddns-send-updates: true` on KeaDhcp4Server or KeaDhcp6Server
- Set `ddns-qualifying-suffix` to the DNS domain
- D2 listens on the configured address/port for NCR messages

---

## KeaServer (ks)

An **umbrella resource** that deploys any combination of Kea components through a single CR.

### What It Does

Instead of creating individual KeaDhcp4Server, KeaDhcp6Server, KeaControlAgent, and KeaDhcpDdns resources separately, you can create a single KeaServer that specifies all desired components. The KeaServer controller:

1. For each non-nil component in the spec, creates a child CRD with owner reference
2. For components removed from the spec, deletes the corresponding child CRD
3. Monitors all child CRDs and aggregates their status

### Spec

```yaml
apiVersion: kea.openshift.io/v1alpha1
kind: KeaServer
metadata:
  name: my-kea
spec:
  dhcp4:          # Creates KeaDhcp4Server "my-kea-dhcp4"
    <KeaDhcp4ServerSpec>
  dhcp6:          # Creates KeaDhcp6Server "my-kea-dhcp6"
    <KeaDhcp6ServerSpec>
  controlAgent:   # Deprecated; creates KeaControlAgent "my-kea-ctrl-agent"
    <KeaControlAgentSpec>
  dhcpDdns:       # Creates KeaDhcpDdns "my-kea-ddns"
    <KeaDhcpDdnsSpec>
```

Each section is optional. Only specified components are deployed.

### Child Naming

| Parent KeaServer | Component | Child CRD Name |
|------------------|-----------|----------------|
| `my-kea` | DHCPv4 | `my-kea-dhcp4` |
| `my-kea` | DHCPv6 | `my-kea-dhcp6` |
| `my-kea` | Control Agent | `my-kea-ctrl-agent` |
| `my-kea` | DDNS | `my-kea-ddns` |

### Status

| Field | Description |
|-------|-------------|
| `phase` | `Pending` (no components), `Running` (all ready), `Progressing` (some not ready) |
| `dhcp4Ready` | Whether the DHCPv4 child is running |
| `dhcp6Ready` | Whether the DHCPv6 child is running |
| `controlAgentReady` | Whether the Control Agent child is running |
| `dhcpDdnsReady` | Whether the DDNS child is running |

### Lifecycle

- Deleting the KeaServer automatically deletes all child CRDs (via owner references)
- Removing a component section from the spec deletes only that child
- Updating a component section updates the corresponding child CRD

---

## High Availability

HA is configured via the `high-availability` field. The operator manages an HA pair only for a KeaDhcp4Server; see the end of this list for a KeaDhcp6Server. When the field is set on a KeaDhcp4Server, the operator automatically:

1. Injects `libdhcp_lease_cmds.so` (required for lease synchronization)
2. Injects `libdhcp_ha.so` with the HA configuration
3. Switches the workload from a Deployment to a **StatefulSet**
4. Creates a **headless Service** for stable per-pod DNS names
5. Creates **per-ordinal ConfigMaps** with each pod's `this-server-name` set correctly
6. Runs an **init container** that selects the right ConfigMap based on pod ordinal and resolves peer DNS hostnames to IP addresses (Kea requires numeric IPs in peer URLs)
7. Fills in peer URLs with the HA listener's port (see [HA Listener Port and HTTP Control Sockets](#ha-listener-port-and-http-control-sockets)); Kea binds the HA listener to this server's peer URL, which the init container points at the pod IP
8. Injects **pod anti-affinity** so primary and secondary pods are scheduled on different nodes (preferred/soft constraint)
9. Supports **static peer addresses** — use the `address` field on each peer to assign fixed IPs on the NAD interface (must be in the subnet but outside the DHCP pool)

A KeaDhcp6Server gets only the hooks (items 1 and 2) and the HA listener's port in its peer URLs. It accepts `high-availability` only with one replica and stays a one-pod Deployment, so each DHCPv6 peer is its own KeaDhcp6Server, which names itself in `this-server-name`. Set the `url` of every peer: a URL left empty is filled with the name of a StatefulSet pod, which a DHCPv6 server does not have. From template revision 6 on, its readiness follows the [HA rule](health.md#readiness-of-an-ha-server), and the operator does not step its rolling updates.

### Modes

| Mode | Peer Roles | Behavior |
|------|------------|----------|
| `load-balancing` | `primary` + `secondary` | Both servers actively serve leases, splitting the pool |
| `hot-standby` | `primary` + `standby` | Primary serves all leases; standby takes over on failure |

### How It Works

The operator creates the following resources for an HA deployment:

```
KeaDhcp4Server "dhcp4-ha" (replicas: 2)
  ├── ConfigMap "dhcp4-ha-dhcp4-0-<config revision>"   (this-server-name: server1)
  ├── ConfigMap "dhcp4-ha-dhcp4-1-<config revision>"   (this-server-name: server2)
  ├── Service "dhcp4-ha-dhcp4-hl"      (headless, ClusterIP: None)
  ├── StatefulSet "dhcp4-ha-dhcp4"
  │     ├── Pod "dhcp4-ha-dhcp4-0"     (init: copies ConfigMap-0, resolves DNS)
  │     └── Pod "dhcp4-ha-dhcp4-1"     (init: copies ConfigMap-1, resolves DNS)
  └── ServiceAccount "dhcp4-ha-kea"
```

Each pod's init container:
1. Determines its ordinal from the hostname (`${HOSTNAME##*-}`)
2. Copies the matching ConfigMap's config file to a shared emptyDir volume
3. Resolves all peer hostnames to IP addresses using `nslookup` and replaces them in the config (Kea's HA hook uses `inet_pton` and cannot resolve DNS names)

The headless Service has `publishNotReadyAddresses: true` so that DNS records are available before pods pass readiness checks (required for the init container DNS resolution). The StatefulSet uses `Parallel` pod management policy so both pods start simultaneously.

### Minimal HA Example

```yaml
apiVersion: kea.openshift.io/v1alpha1
kind: KeaDhcp4Server
metadata:
  name: dhcp4-ha
  namespace: kea-system
spec:
  replicas: 2
  interfaces-config:
    interfaces: ["net1"]
    dhcp-socket-type: raw
  placement:
    podAnnotations:
      k8s.v1.cni.cncf.io/networks: "dhcp-net"   # Your NAD name
  subnet4:
    - id: 1
      subnet: "192.168.1.0/24"
      pools:
        - pool: "192.168.1.100 - 192.168.1.200"
  control-socket:
    socket-type: http
    socket-port: 8000
  high-availability:
    this-server-name: server1    # Overridden per-pod by the operator
    mode: load-balancing
    heartbeat-delay: 10000
    max-response-delay: 60000
    max-unacked-clients: 10
    peers:
      - name: server1
        role: primary
        auto-failover: true
      - name: server2
        role: secondary
        auto-failover: true
    # Peer URLs are auto-generated from StatefulSet DNS
```

### HA with Network Attachment Definition (NAD)

When running on OpenShift with a secondary network (e.g., a VLAN via OVN-Kubernetes `ClusterUserDefinedNetwork`), the operator can automatically assign per-pod IPs on the NAD interface. This is needed when the NAD has IPAM disabled.

The operator derives the NAD interface from `interfaces-config.interfaces` (skipping `eth0`, `lo`, and `*`) and the subnet from the first entry in `subnet4`. You can assign static IPs to each peer using the `address` field (recommended — choose IPs in the subnet but outside the DHCP pool). If `address` is omitted, the operator auto-assigns IPs as subnet base + ordinal + 2 (e.g., for `10.200.0.0/24`, pod-0 gets `10.200.0.2`, pod-1 gets `10.200.0.3`).

```yaml
apiVersion: kea.openshift.io/v1alpha1
kind: KeaDhcp4Server
metadata:
  name: dhcp4-ha
  namespace: kea-system
spec:
  replicas: 2
  interfaces-config:
    interfaces: ["net1"]           # NAD interface name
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
        url: "http://dhcp4-ha-dhcp4-0.dhcp4-ha-dhcp4-hl.kea-system.svc.cluster.local:8000/"
        role: primary
        address: "10.200.0.5"     # Static IP on NAD (in subnet, outside pool)
      - name: server2
        url: "http://dhcp4-ha-dhcp4-1.dhcp4-ha-dhcp4-hl.kea-system.svc.cluster.local:8000/"
        role: secondary
        address: "10.200.0.6"     # Static IP on NAD (in subnet, outside pool)
  placement:
    podAnnotations:
      k8s.v1.cni.cncf.io/networks: dhcp    # NAD name
  container:
    imagePullPolicy: Always
```

**Prerequisites for NAD-based HA:**

1. A `ClusterUserDefinedNetwork` or equivalent CNI network must exist (e.g., localnet topology, VLAN 200)
2. A `NetworkAttachmentDefinition` named in the pod annotation must be available in the namespace — label `kea-system` to match your CUDN's `namespaceSelector` (e.g., `kubectl label namespace kea-system dhcp_test=true`)
3. When deploying to `kea-system`, the operator automatically applies the `kea-dhcp` SCC and binds it to the service account — no manual steps needed
4. For custom namespaces, manually apply the SCC:
   ```bash
   oc apply -f config/scc/kea-dhcp-scc.yaml   # one-time, cluster-scoped
   oc adm policy add-scc-to-user kea-dhcp -z <cr-name>-kea -n <your-namespace>
   ```
5. DHCP client pods on a NAD do **not** need extra capabilities — they use standard UDP broadcast sockets for DHCP

### Peer URL Format

Peer URLs must follow the StatefulSet DNS pattern:

```
http://<cr-name>-<component>-<ordinal>.<cr-name>-<component>-hl.<namespace>.svc.cluster.local:<port>/
```

For a CR named `dhcp4-ha` in namespace `kea-system` with `socket-port: 8000`:

| Peer | URL |
|------|-----|
| Pod 0 | `http://dhcp4-ha-dhcp4-0.dhcp4-ha-dhcp4-hl.kea-system.svc.cluster.local:8000/` |
| Pod 1 | `http://dhcp4-ha-dhcp4-1.dhcp4-ha-dhcp4-hl.kea-system.svc.cluster.local:8000/` |

The naming components are:
- `<cr-name>-<component>-<ordinal>` — StatefulSet pod hostname
- `<cr-name>-<component>-hl` — headless Service name (suffix `-hl`)

### HA Spec Fields

| Field | Default | Description |
|-------|---------|-------------|
| `this-server-name` | (required) | Server name in the HA cluster; overridden per-pod by the operator |
| `mode` | `load-balancing` | `load-balancing` or `hot-standby` |
| `heartbeat-delay` | `10000` | Heartbeat interval in milliseconds |
| `max-response-delay` | `60000` | Max wait time for partner response (ms) |
| `max-ack-delay` | `10000` | Max wait time for acknowledgment (ms) |
| `max-unacked-clients` | `10` | Unacked clients before failover (0 = immediate) |
| `send-lease-updates` | `true` | Send lease updates to partner |
| `sync-leases` | `true` | Sync leases on startup |
| `sync-timeout` | — | Sync timeout in milliseconds |
| `sync-page-limit` | — | Leases per sync page |
| `delayed-updates-limit` | — | Max queued lease updates |
| `peers[]` | (required) | At least 2 peers (see below) |
| `tls` | — | TLS configuration for peer communication |
| `multi-threading` | — | HA-specific multi-threading settings |
| `http-listener-port` | `control-socket.socket-port`, else `8000` | Port of the HA listener: used in auto-generated peer URLs and the HA Services; peer URLs you set must use it (see below) |

### HA Listener Port and HTTP Control Sockets

Kea's HA hook listens for peer traffic on **this server's peer URL**: the
init container replaces the URL's host with the pod IP, and Kea binds that
address and port. (Kea 3.0.2 ignores the `http-listener-address` and
`http-listener-port` keys the operator also renders.) Peers reach each other
through the per-pod Services, whose `port` and `targetPort` are the same
port. The operator picks it from `high-availability.http-listener-port`,
else from `control-socket.socket-port` (the only choice before
`http-listener-port` existed, so existing servers keep their port and their
pods), else `8000`.

An HTTP `control-socket` on the same port works on a loopback
`socket-address` (Kea's default, `127.0.0.1`), where only processes in the
pod, such as the Stork agent, can reach it, and on the address of another
interface, such as a NAD. It collides with the HA listener on a wildcard
(`0.0.0.0`, `::`) or on the pod's own address. To reach the control socket
through the operator's Service, listen on `0.0.0.0` and give the HA listener
its own port:

```yaml
  control-socket:
    socket-type: http
    socket-address: 0.0.0.0   # the operator's <name>-dhcp4 Service reaches it
    socket-port: 8001
  high-availability:
    http-listener-port: 8000
```

The operator refuses a colliding combination (`ConfigurationValid=False`,
`RenderError`, naming `http-listener-port`) instead of deploying a pod that
fails with `Address in use`; setting the field clears it. The rule matches
what `kea-dhcp4` 3.0.2 does for each of these addresses, including HTTPS
sockets, which the CRD does not offer yet. The control socket accepts every
Kea command and the CRDs don't expose its authentication; restrict the
Service with a NetworkPolicy, and on HA servers keep the peers' port open
between them (see [HTTP control socket and its Service](#http-control-socket-and-its-service)).

### Peer Fields

| Field | Description |
|-------|-------------|
| `name` | Unique peer name; must match `this-server-name` on the corresponding pod |
| `url` | Peer's HTTP endpoint URL (auto-generated if omitted; must use StatefulSet DNS format if set) |
| `role` | `primary`, `secondary` (load-balancing), `standby` (hot-standby), or `backup` |
| `address` | Static IP address on the NAD interface; must be in the subnet but outside the DHCP pool (optional — auto-assigned if omitted) |
| `auto-failover` | Enable automatic failover for this peer (default: `true`) |

### TLS for HA

Optionally secure peer communication with TLS:

```yaml
high-availability:
  tls:
    secretRef:
      name: kea-ha-tls
    certRequired: true
```

The referenced Secret must be of type `kubernetes.io/tls` with `tls.crt`, `tls.key`, and optionally `ca.crt`.

### Verifying HA Status

After deploying an HA CR, verify the setup:

```bash
# Check pods are running
kubectl get pods -n <namespace> -l app.kubernetes.io/instance=<cr-name>

# Verify HA state in logs (look for LOAD-BALANCING or HOT-STANDBY)
kubectl logs <pod-name> -c dhcp4 | grep HA_STATE_TRANSITION

# Check per-pod IPs on the DHCP interface
kubectl exec <pod-name> -c dhcp4 -- ip addr show <interface>

# Test DHCP lease from a client pod
kubectl exec <client-pod> -- udhcpc -i net1 -n -q -t 5
```

Both pods should transition through `WAITING → SYNCING → READY → LOAD-BALANCING` (or `HOT-STANDBY`). Heartbeat messages in the logs confirm ongoing peer communication.

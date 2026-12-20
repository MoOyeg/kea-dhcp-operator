# Experimental DHCPv6 hot standby

Use a new resource, not an in-place migration. Set replicas to two and
declare exactly two peers, primary then standby. Leave peer URLs empty
for the generated per-peer Services. The init container needs IPv4 DNS
answers for these Services. Give the DHCP listener its own isolated network.
Bind each reachable relay destination explicitly; an interface name alone
can leave only multicast and link-local sockets open.

## PostgreSQL lease storage for managed DHCPv4 and DHCPv6 pairs

Choose one of the following layouts per protocol. Provision the matching
Kea schema and Secrets before deploying. The examples are spec fragments:
keep your existing peers and mode. The ClaimTemplate below is required
for DHCPv6 DUIDs; omit leaseStorage with PostgreSQL for DHCPv4.

**Independent databases:** leave send-lease-updates and sync-leases at
their defaults or enable both. Use separate credentials. For s1 and s2:

```yaml
lease-database:
  type: postgresql
  host: postgres.example.svc
  name: "lease_{peer}"
  credentialsSecretRef:
    name: "db-{peer}"
leaseStorage:
  type: ClaimTemplate
  size: 1Gi
```

The operator resolves lease_s1 and lease_s2 and reads username and password
from db-s1 and db-s2. Peer names should be short, lowercase DNS labels.
Do not reorder or rename peers after provisioning. Each ordinal needs its
original claim for the server DUID even when leases are in PostgreSQL.
The init container mounts all rendered peer configurations; these peers
must belong to the same trust boundary.

**Shared database:** use a fixed database name and explicitly disable
both lease replication settings. This also applies to existing managed
DHCPv4 pairs with a fixed PostgreSQL name before upgrading this operator.
Use a fixed Secret or db-{peer} for separate logins to the same database.

```yaml
lease-database:
  type: postgresql
  host: postgres.example.svc
  name: kea
  credentialsSecretRef:
    name: db-shared
high-availability:
  mode: hot-standby
  this-server-name: s1
  send-lease-updates: false
  sync-leases: false
  peers:
    - name: s1
      role: primary
    - name: s2
      role: standby
leaseStorage:
  type: ClaimTemplate
  size: 1Gi
```

Both protocols can use the same schema (lease4 and lease6). A database
outage then affects both peers and both protocols. Test database failover
and renewals in isolation. The operator cannot verify actual database
targets across separate resources. Never switch layouts on live leases
without a migration and rollback plan. See [ISC guidance](https://kb.isc.org/docs/kea-unique-databases).

## DHCPv6 checks

Readiness also requires an unconnected UDP6 socket on port 547 in the pod
network namespace. This is not proof of interface reachability or process
ownership. Verify Relay-forward/Relay-reply and Renew from a test client.
Test network partition handling before use. This preview does not handle
automatic migration, database provisioning, or upstream prefix routing.

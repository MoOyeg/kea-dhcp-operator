# Experimental DHCPv6 hot standby

Use a new resource, not an in-place migration. Set replicas to two and
declare exactly two peers, primary then standby. Leave peer URLs empty
for the generated per-peer Services. The init container needs IPv4 DNS
answers for these Services. Give the DHCP listener its own isolated network.
Bind each reachable relay destination explicitly; an interface name alone
can leave only multicast and link-local sockets open.

For PostgreSQL, provision two independent databases with the matching Kea
schema and separate credentials before creating the resource. Example
spec fragment for peers named s1 and s2:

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

Readiness also requires an unconnected UDP6 socket on port 547 in the pod
network namespace. This is not proof of interface reachability or process
ownership. Verify Relay-forward/Relay-reply and Renew from a test client.
Test network partition handling before use. This preview does not handle
automatic migration, database provisioning, or upstream prefix routing.

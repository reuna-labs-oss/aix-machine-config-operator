# AIX service gateway

AIX pods in the `aix-host` class run on the node's network (those in `aix-wpar`
have none, so this page does not apply to them), and AIX has no kube-proxy, iptables or
OVN. Without help, an AIX node cannot reach any ClusterIP Service, including
cluster DNS (`openshift-dns/dns-default`, usually `172.30.0.10`). OpenShift
itself stays unmodified, so AMCO provides the path: the
**aix-service-gateway**, a Deployment on Linux nodes, and the
**aix-service-proxy**, an `amco-agent` mode on each AIX node.

```
 AIX node                                          Linux node(s)
 ───────────────────────────────────────           ─────────────────────────────────────────
 process ──▶ 172.30.0.10:53 (lo0 alias)            aix-service-gateway pod (2 replicas)
              │ aix-service-proxy (SRC)             │
              │  listens on every ClusterIP:port    │  verify client cert → node is AIX?
              │  UDP DNS → DNS-over-TCP             │  dest inside .spec.serviceNetwork?
              └── TLS 1.3, kubelet client cert ───▶ NodePort ──▶ dial ClusterIP:port ──▶ Service
                  "tcp 172.30.0.10:53\n" / "ok\n"       (OVN / kube-proxy in the pod's netns)
```

## How it works

### Gateway (Linux)

`cmd/aix-service-gateway` runs from the operator image
(`manifests/13-…` to `15-…`). It is exposed by the `NodePort` Service
`aix-service-gateway`, because AIX nodes can reach Linux nodes' InternalIPs on
the machine network but nothing inside the cluster network.

For each connection it:

1. Completes a TLS 1.3 handshake. The serving certificate comes from the
   OpenShift service CA (the Service is annotated with
   `service.beta.openshift.io/serving-cert-secret-name: aix-service-gateway-tls`).
   The client must present a certificate that chains to the kube-apiserver
   client CA. The gateway reads that CA from
   `kube-system/extension-apiserver-authentication` key `client-ca-file` and
   reloads it when it changes.
2. Requires the certificate subject to be CN `system:node:<name>` with O
   `system:nodes`: a kubelet client certificate. The Node `<name>` must exist
   and carry `kubernetes.io/os=aix`. A deleted or relabelled node loses access
   for new connections at once.
3. Reads one request line, `tcp <ip>:<port>\n`, and refuses any destination
   outside the cluster Service network. The Service network comes from
   `network.config.openshift.io/cluster` `.spec.serviceNetwork`, and the
   gateway watches it.
4. Dials the destination and replies `ok\n` or `err <reason>\n`. It then copies
   bytes both ways. When one side's input ends, the gateway half-closes the
   other side (TCP FIN, or TLS `close_notify`). It aborts a connection after
   `--idle-timeout` (default 1h) without traffic in either direction.
5. Logs node, destination, byte counts and duration at `--v=2`.

Each node may hold at most `--max-conns-per-node` (default 512) concurrent
connections. `/healthz` on port 8081 reports ready only after the following
are all loaded: the client CA, the node cache, the Service network and the
serving certificate. `/livez` reports that the process is up.

### Proxy (AIX)

`amco-agent proxy` runs as the SRC subsystem `aix-service-proxy`, installed by
`hack/aix/install-service-proxy.sh` (after `install-agent.sh`; it reuses the
binary and the `amco-agent` kubeconfig). It:

* Watches all Services. It looks at every IPv4 ClusterIP of every Service that
  is not headless and not `ExternalName`:
  * It adds the ClusterIP to `lo0` as a /32 alias:
    `ifconfig lo0 alias <ip> netmask 255.255.255.255`.
  * It listens on `<ip>:<port>` for every TCP port and forwards each accepted
    connection through the gateway.
* For the cluster DNS Service (`--dns-service`, default
  `openshift-dns/dns-default`), it also listens on its UDP ports. Each query is
  relayed as DNS over TCP (two-byte length prefix) to the same ClusterIP and
  port. Idle tunnels are pooled and reused. An answer larger than the client
  accepts (512 bytes, or its EDNS0 size) is returned truncated with the TC
  bit, and the client retries over TCP. TCP port 53 is proxied like any other
  port.
* Discovers the gateway from the `aix-service-gateway` Service's `nodePort`
  and the InternalIPs of Ready `kubernetes.io/os=linux` nodes. It prefers the
  endpoint that last worked, spreads new choices randomly, and fails over to
  the next endpoint when a connection or handshake fails. `--gateway` sets the
  endpoints statically instead.
* Trusts the gateway's certificate through the service CA, read from the
  ConfigMap `openshift-service-ca.crt` in the AMCO namespace (OpenShift
  creates it in every namespace). It verifies the name
  `aix-service-gateway.aix-machine-config-operator.svc` explicitly, because it
  connects to a node IP.
* Authenticates with the node's kubelet client certificate
  (`/var/lib/kubelet/pki/kubelet-client-current.pem`, certificate and key in
  one file). It re-reads the file whenever it changes, so kubelet certificate
  rotation needs no restart.

#### lo0 aliases

* **Recording.** Every alias the proxy adds is first recorded in
  `/var/lib/amco/service-proxy-aliases.json`.
* **What it removes.** The proxy only removes addresses recorded there. An
  address already on `lo0` that the proxy did not add is used as-is and never
  removed.
* **At start-up.** Recorded aliases that are no longer wanted are removed.
  Recorded aliases that are missing are dropped from the file; for example, a
  reboot clears aliases, because they are not written to the ODM.
* **On stop.** The proxy leaves its aliases in place, so a restart does not
  disturb clients. `install-service-proxy.sh -u` removes them with
  `amco-agent proxy --cleanup`.

## Trust argument

**Who can use the gateway.** The gateway accepts a connection only from a
holder of a key whose certificate the kube-apiserver would accept as an AIX
node's kubelet:

* The certificate must be signed by the apiserver's own client CA.
* It must carry a node identity.
* It must name a Node labelled `kubernetes.io/os=aix`.

Anyone who has that key can already act as that node against the API, which
is far more than this gateway grants. Linux node identities are refused, as
are users and service accounts with client certificates, even
`system:masters`.

**What it can reach.** It reaches only addresses inside the Service network:
ClusterIPs. Any pod, and any Linux node's host network, can reach the same
addresses. The gateway gives an AIX node what a Linux host-network process
already has, and nothing more. It never reaches pod IPs, node IPs, the machine
network or the internet.

**How it looks to the destination.** Services see each connection as coming
from a gateway pod in the namespace `aix-machine-config-operator`, not from
the AIX node:

* **NetworkPolicy.**
  * **Deny policies.** A namespace with a default-deny ingress policy must
    explicitly allow the gateway pods (for example by
    `namespaceSelector: kubernetes.io/metadata.name=aix-machine-config-operator`
    and `podSelector: app=aix-service-gateway`) for AIX nodes to reach its
    Services.
  * **Allow policies.** Allowing the gateway allows **every** AIX node.
    NetworkPolicy cannot tell AIX nodes apart.
  * **Host-network rules.** Policies that allow host-network or node traffic
    do not match gateway traffic.
* **Source IPs.** Source-IP-based controls, logs and `sessionAffinity:
  ClientIP` see the two gateway pod IPs.
* **Attribution.** The gateway's V(2) log is the only record of which node
  opened which connection.

**Integrity and confidentiality.** Between the AIX node and the gateway, the
traffic is TLS 1.3 with mutual authentication. Between the gateway and the
Service it is whatever the cluster network provides, as for any pod.

**Gateway permissions.** The gateway has read-only access to:

* Nodes;
* `networks.config.openshift.io`;
* the client CA ConfigMap.

**Proxy permissions.** The proxy uses the `amco-agent` service account. That
account gains `list`/`watch` on Services cluster-wide, which exposes Service
names, IPs and ports but not Endpoints or Secrets. The proxy writes nothing,
so the node-update ValidatingAdmissionPolicy
(`manifests/06-agent-admission-policy.yaml`) is unaffected.

## Limits

* **Supported traffic.**
  * **TCP to IPv4 ClusterIPs only.** IPv6 ClusterIPs of dual-stack Services are
    skipped.
  * **UDP only for the cluster DNS Service.** Other UDP, and all SCTP, is not
    supported.
  * **Not supported:** headless Services (no ClusterIP; their names resolve to
    pod IPs, which the gateway refuses), `ExternalName` Services, and pod IPs.
* **Cluster DNS answers.**
  * **Through the proxy.** Cluster DNS answers for normal Services are
    ClusterIPs, which the proxy serves.
  * **Bootstrap.** Do not point the AIX host's own `/etc/resolv.conf` at the
    cluster DNS IP for the names the proxy itself needs (the API server
    `api-int` name in the kubeconfig). The proxy must reach the API server
    before it can serve DNS.
* **`internalTrafficPolicy: Local` Services** are dialled from the gateway
  pod's node, so they only work if that node has a local endpoint.
* **Client certificate.** The proxy authenticates with the node's kubelet
  client certificate, which AMCO approves when the node joins
  ([joining-aix-nodes.md](joining-aix-nodes.md)). Install the proxy after the
  kubelet has joined, so that the certificate exists.
* **Throughput.** Every connection costs a TLS session to the gateway; there
  is no multiplexing. DNS reuses pooled tunnels, but TCP Services do not.
* **NodePort reachability.** NodePorts (30000–32767) on Linux nodes must be
  reachable from AIX nodes on the machine network.
* **Gateway restarts.** A gateway pod restart cuts the connections it carries.
  Clients reconnect through the other replica.

## (verify on AIX)

These have not run on AIX hardware yet:

* **ifconfig path.** `/usr/sbin/ifconfig` (`pkg/aix/ifconfig.go`
  `CmdIfconfig`).
* **Alias and delete syntax.**
  * Adding: `ifconfig lo0 alias <ip> netmask 255.255.255.255`.
  * Removing: `ifconfig lo0 delete <ip>`.
  * `ifconfig lo0` output format: the `inet <addr> netmask …` lines.
* **Port binding.** Binding to a ClusterIP alias on `lo0`, including UDP 53,
  and replies leaving from that address.
* **Routing.** Local connections to an aliased ClusterIP stay on `lo0` even
  when a route for the Service network points elsewhere.
* **ARP.** AIX does not answer ARP on `en*` for addresses that exist only on
  `lo0`. Nothing on the machine network should ARP for Service IPs, but check
  it anyway.
* **SRC subsystem.** `mkssys` and `mkitab` for `aix-service-proxy` as written
  in `hack/aix/install-service-proxy.sh`, and the order at boot after
  `rctcpip`.
* **Resolver.** The AIX resolver (and Go's) accepts the truncated (TC) UDP
  answer and retries over TCP to the same address.

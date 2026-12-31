# Joining AIX nodes to an OpenShift cluster

This is the procedure for adding an AIX LPAR to an existing, unmodified
OpenShift cluster as a worker node. It is the AIX counterpart of adding a
bring-your-own-host Windows node with WMCO. Nothing in OpenShift is patched,
overridden or set to `Unmanaged`. What gets installed is listed in
[openshift-compatibility.md](openshift-compatibility.md).

> Status: every piece below is unit tested and cross-built for AIX. The
> procedure as a whole has not yet run end to end against a live cluster.
> Items marked **(verify)** are AIX or cluster behaviour still to be
> confirmed on real hardware.

## Supported versions

| OpenShift | Kubernetes | AIX kubelet branch (reuna-labs-oss/kubernetes-aix) |
|---|---|---|
| 5.0 | 1.36 | `aix-port-5.0` |
| 4.20 (EUS) | 1.33 | `aix-port-4.20` |

(The branch names above are the ones the kubelet port will be published
under.)

The AIX kubelet must never be newer than the API server. OpenShift's
kube-apiserver-operator includes AIX nodes in its kubelet version-skew check,
so an AIX kubelet that falls too far behind sets `Upgradeable=False` and holds
the cluster's next minor upgrade. That behaviour is correct, but it means the
AIX kubelet must be upgraded on the cluster's schedule. On 4.x, a kubelet
built for an even (EUS) release covers the next two minors, so a 4.20 build
serves 4.20 → 4.22.

AIX: 7.2 or later (the agent checks `oslevel -s` and refuses to start on older levels).

## Prerequisites

- Network: the AIX LPAR reaches the API server's internal endpoint
  (`api-int`, port 6443) and the Linux nodes' InternalIPs. The control plane
  reaches the AIX node on 10250 (logs, exec, metrics).
- On the AIX node: containerd-aix installed as the SRC subsystem `containerd`.
  Its `/etc/containerd/config.toml` must contain
  `imports = ["/etc/containerd/conf.d/*.toml"]`.
- Binaries: `amco-agent` (`make agent-aix`) and the AIX `kubelet`. Build the
  kubelet from the branch for your OpenShift version, from a clean tree, with
  `./openshift-hack/build-aix-kubelet.sh`. The script stamps the release
  version (`v1.33.13`, `v1.36.6`) that OpenShift's skew check reads. Branch
  4.20 needs Go 1.24 or later.

## 1. Install AMCO (once per cluster)

```
oc apply -f manifests/
```

This creates the operator, the AIX pool, the AIX RuntimeClasses, the
`aix-restricted` SCC and the `aix-pods` admission policy. Check that the
default pool has rendered:

```
oc get aixconfigpool aix -o jsonpath='{.status.renderedConfig}{"\n"}'
```

## 2. List the host (cluster side)

Add the node name and its IP to `aix-instances`. AMCO approves kubelet
certificates only for names listed there. This step is what authorizes the
host to join.

```
oc -n aix-machine-config-operator patch configmap aix-instances \
  --type merge -p '{"data":{"aixprod01":"10.20.0.11"}}'
```

## 3. Produce the node's credentials and seed configuration

```
hack/agent-kubeconfig.sh          > agent-kubeconfig
hack/node-bootstrap-kubeconfig.sh > bootstrap-kubeconfig
hack/rendered-config.sh aix       > rendered.json
```

Copy these three files, `amco-agent`, `kubelet` and the `hack/aix/*.sh`
scripts to the node. The two kubeconfigs are credentials: copy them over
SSH and delete the local copies.

## 4. On the AIX node (as root)

```
# The node agent (SRC subsystem amco-agent).
./install-agent.sh -b ./amco-agent -k ./agent-kubeconfig

# Seed the cluster's configuration before the kubelet first starts:
# kubelet.conf (cluster DNS, CA, TLS profile, the os=aix taint), registry
# mirrors and CAs, and containerd's AIX runtime handlers.
/opt/amco/bin/amco-agent apply -f ./rendered.json --no-restart
stopsrc -s containerd; startsrc -s containerd

# The kubelet (SRC subsystem kubelet).
./install-kubelet.sh -b ./kubelet -k ./bootstrap-kubeconfig -i 10.20.0.11
```

## 5. Watch it join

```
oc get csr -w           # two requests per node, approved by AMCO (Reason AMCOApproved)
oc get node aixprod01 -o wide
oc get aixconfigpool aix
```

The node registers with the `os=aix:NoSchedule` taint, and AMCO adds the
`node-role.kubernetes.io/aix` role. Once the agent reports in, it gets the
pool's configuration and the cluster pull secret
(`/var/lib/kubelet/config.json`), and from then on it follows every change to
the cluster's CAs, mirrors, KubeletConfig and ContainerRuntimeConfig, as RHCOS
nodes do.

Then install the service proxy, which needs the kubelet's client
certificate, so only after the node has joined. It makes ClusterIP Services
and cluster DNS reachable from the AIX node, and it publishes the internal
image registry in `/etc/hosts` so that containerd can pull from
`image-registry.openshift-image-registry.svc:5000`
([service-gateway.md](service-gateway.md)):

```
./install-service-proxy.sh
```

When all your nodes have joined, revoke the join token:

```
oc -n aix-machine-config-operator delete secret aix-node-bootstrapper-token
```

To add more nodes later, re-apply `manifests/08-node-bootstrapper.yaml`; it
issues a new token.

## 6. Run a workload

Grant the SCC to the workload's service account, then name an AIX
RuntimeClass:

```
oc adm policy add-scc-to-user aix-restricted -z my-app -n my-project
```

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: my-app
spec:
  replicas: 1
  selector: {matchLabels: {app: my-app}}
  template:
    metadata: {labels: {app: my-app}}
    spec:
      serviceAccountName: my-app
      runtimeClassName: aix-wpar      # or aix-host
      hostNetwork: true               # required: no AIX pod network yet
      containers:
      - name: app
        image: image-registry.openshift-image-registry.svc:5000/my-project/my-app:aix
        ports: [{containerPort: 9080}]
```

The RuntimeClass places the pod on an AIX node and tolerates the taint. A
normal `Service` and `Route` in front of it work unchanged: OVN load-balances
from Linux nodes to the AIX node's IP. To call cluster Services from the AIX
side, see [service-gateway.md](service-gateway.md).

With `aix-host`, also set `securityContext.runAsGroup` to a non-zero gid. The
first gid of the namespace's `openshift.io/sa.scc.supplemental-groups`
annotation is a good choice. Under `aix-host`, gid 0 would be AIX's `system`
group on the host.

## Removing a node

```
oc adm drain aixprod01 --ignore-daemonsets
oc delete node aixprod01
oc -n aix-machine-config-operator patch configmap aix-instances --type json \
  -p '[{"op":"remove","path":"/data/aixprod01"}]'
# on the node:
./install-kubelet.sh -u; ./install-agent.sh -u
```

Deleting the Node object is also how a node re-joins after losing its
certificates. AMCO never lets the bootstrap token take over an existing node.

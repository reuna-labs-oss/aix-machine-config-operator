# Joining AIX nodes to an OpenShift cluster

This is the procedure for adding an AIX LPAR to an existing, unmodified
OpenShift cluster as a worker node. It is the AIX counterpart of adding a
bring-your-own-host Windows node with WMCO. Nothing in OpenShift is patched,
overridden or set to `Unmanaged`. What gets installed is listed in
[openshift-compatibility.md](openshift-compatibility.md).

> **Never run in a full OpenShift cluster.** On 2027-01-01 an AIX 7.2 TL4 node (in
> an emulator) joined two one-node clusters with this procedure and ran pods: a
> Kubernetes 1.36.4 cluster made with kind, with the 5.0 kubelet, and MicroShift 4.20
> built from OKD, with the 4.20 kubelet. Neither has OpenShift's operators,
> OVN-Kubernetes or the internal image registry. Nor have AIX 7.3 or POWER hardware
> been tried.
>
> What was run there is listed in
> [openshift-compatibility.md](openshift-compatibility.md#what-has-been-run).

## Supported versions

| OpenShift | Kubernetes | AIX kubelet branch (reuna-labs-oss/kubernetes-aix) |
|---|---|---|
| 5.0 | 1.36 | `aix-port-5.0-secctx` |
| 4.20 (EUS) | 1.33 | `aix-port-4.20` |

Do not use `aix-port-5.0`: it is an earlier state of the 5.0 port. Its kubelet
does not pass the pod's security context to the runtime, so containers run as
root, and does not refuse pods that are not AIX pods. It also has no build
script.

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
  reaches the AIX node on 10250 (logs, exec, port-forward, metrics).
- The files of a [release of AIXShift](https://github.com/reuna-labs-oss/aixshift/releases),
  which has all of the following, or your own builds.
- Binaries: `amco-agent` (`make agent-aix`), containerd-aix (`containerd` and
  `containerd-shim-wpar-v1`) and the AIX `kubelet`. Build the
  kubelet from the branch for your OpenShift version, from a clean tree, with
  `./openshift-hack/build-aix-kubelet.sh`. The script stamps the release
  version (`v1.33.13`, `v1.36.6`) that OpenShift's skew check reads. Branch
  4.20 needs Go 1.24 or later.

- Space: the file systems of a new AIX are too small. The programs need about
  400 MB in `/opt`. Images, containers and logs are in `/var`; give it 3 GB more, or
  make a file system for `/var/lib/containerd`.

## 1. Install AMCO (once per cluster)

With a release of AIXShift, push its image to a registry that the cluster can pull
from and apply its manifests, as its README describes. From this repository, build
an image, push it, and install AMCO with it:

```
make image  IMAGE=registry.example.com/me/amco:v1
podman push       registry.example.com/me/amco:v1
make deploy IMAGE=registry.example.com/me/amco:v1
```

`make deploy` applies the manifests with your image in both Deployments (the
operator and the service gateway) and refuses to run without one. Do not use
`oc apply -f manifests/`: the files there carry `AMCO_IMAGE_NOT_SET`, and the
pods would stay in `InvalidImageName`. `make manifests IMAGE=...` only writes the
finished files, to `_output/manifests`.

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

Copy these three files, `amco-agent`, `kubelet`, a directory `containerd-aix`
with the containerd binaries, and the `hack/aix/*.sh` scripts to the node. The two kubeconfigs are credentials: copy them over
SSH and delete the local copies.

## 4. On the AIX node (as root)

AMCO restarts containerd and the kubelet through SRC under the names
`containerd` and `kubelet`, which these scripts register. If one of them is not
registered, for example because containerd was started by hand, the agent
changes nothing and reports the node `Degraded`.

```
# containerd-aix (SRC subsystem containerd).
./install-containerd.sh -d ./containerd-aix

# For aix-wpar pods: the template from which containerd makes WPARs, from
# contrib/aix in the containerd-aix repository. Without it, a WPAR takes longer
# than the kubelet waits. Repeat this after each update of AIX.
./build-wpar-template.sh -p rootvg:4G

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

A `KubeletConfig` or `ContainerRuntimeConfig` applies to AIX nodes if its
`machineConfigPoolSelector` matches the labels of the `AIXConfigPool`, not those
of a `MachineConfigPool`:

```yaml
  machineConfigPoolSelector:
    matchLabels: {pools.amco.reuna-labs.io/aix: ""}
```

What the cluster asks for and AIX nodes cannot do, such as some mirrors, is listed
in the `status.warnings` of the pool.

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
      runtimeClassName: aix-host
      hostNetwork: true               # required: no AIX pod network yet
      dnsPolicy: ClusterFirstWithHostNet   # to resolve the names of Services
      securityContext:
        runAsGroup: 1000680000        # not 0; see below
      containers:
      - name: app
        # An image for aix/ppc64. It listens on port 9080 of the node itself.
        image: image-registry.openshift-image-registry.svc:5000/my-project/my-app:aix
        ports: [{containerPort: 9080}]
        resources:
          requests: {cpu: 500m, memory: 512Mi}   # no limits; see below
```

The pod uses the node's network, so two pods on one node cannot use the same
port: with more than one replica, or a rolling update on a single node, the
second pod stays `Pending`. Set `strategy: {type: Recreate}` for a single node.

The RuntimeClass places the pod on an AIX node and tolerates the taint. A
normal `Service` and `Route` in front of it work unchanged: OVN load-balances
from Linux nodes to the AIX node's IP. To call cluster Services from the AIX
side, see [service-gateway.md](service-gateway.md).

This is for `aix-host` only. A container in the `aix-wpar` class has no network
that can be reached, not even from its own node, so use that class only for work
that needs none. It does allow CPU and memory limits.

With `aix-host`, leave out the limits: the runtime cannot enforce them there, and
the `aix-pods` policy refuses them. A `LimitRange` in the namespace adds limits
by itself, so such a namespace cannot run `aix-host` pods. Always set
`securityContext.runAsGroup` to a non-zero gid. The
first gid of the namespace's `openshift.io/sa.scc.supplemental-groups`
annotation is a good choice. Under `aix-host`, gid 0 would be AIX's `system`
group on the host.

What an AIX pod may not ask for is listed at the top of
[manifests/12-aix-pod-admission-policy.yaml](../manifests/12-aix-pod-admission-policy.yaml).
Logs, `oc exec`, `oc port-forward` and metrics need more than the join; see
[openshift-compatibility.md](openshift-compatibility.md#gaps-on-the-aix-side-ours-to-close).

## Removing a node

```
oc adm drain aixprod01 --ignore-daemonsets
oc delete node aixprod01
oc -n aix-machine-config-operator patch configmap aix-instances --type json \
  -p '[{"op":"remove","path":"/data/aixprod01"}]'
# on the node:
./install-service-proxy.sh -u; ./install-kubelet.sh -u; ./install-agent.sh -u; ./install-containerd.sh -u
```

The last command also deletes the credentials of the node (kubeconfigs,
certificates and the pull secret). Without that, the node could not join another
cluster: a kubelet that has certificates never uses a new bootstrap kubeconfig.

Deleting the Node object is also how a node re-joins after losing its
certificates. AMCO never lets the bootstrap token take over an existing node.

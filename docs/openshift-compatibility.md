# AIX nodes on stock OpenShift: what changes, what doesn't

AIX nodes join an OpenShift 4.20 or 5.0 cluster **without modifying anything
Red Hat ships**. Nothing is patched, nothing uses `unsupportedConfigOverrides`,
no ClusterVersion override is set and no operator is set to `Unmanaged`. AIX
hosts join as bring-your-own-host nodes, the way WMCO adds Windows nodes. The
groundwork Red Hat laid for Windows (OS-scoped DaemonSets, an MCO that ignores
nodes outside its pools) is what makes this possible.

The findings below come from reading the OpenShift source on `release-4.20`
and `release-5.0`. Code paths are named so they can be rechecked against later
releases. **They have not been observed on a running cluster: no AIX node has
joined one yet.**

## What AMCO adds to the cluster

All of it is additive (`make deploy`) and removable with `oc delete -f manifests/`.

| Object | Why |
|---|---|
| `aix-machine-config-operator` namespace, Deployment, CRD `AIXConfigPool` | Renders node configuration from the same objects the MCO uses (ControllerConfig, Image, IDMS/ITMS, KubeletConfig, ContainerRuntimeConfig) |
| CSR approver (in the operator) | `cluster-machine-approver` only approves nodes that have a `Machine`. AMCO approves AIX kubelets listed in the `aix-instances` ConfigMap, as WMCO does with `windows-instances` |
| `aix-node-bootstrapper` service account | The kubelet bootstrap identity (bound to the stock `system:node-bootstrapper` role) |
| RuntimeClasses `aix-wpar`, `aix-host` | Workloads opt in to AIX; scheduling and tolerations come from the RuntimeClass |
| SCC `aix-restricted` | `restricted-v2` plus host network (AIX pods have no pod network yet) |
| ValidatingAdmissionPolicies `aix-pods`, `amco-agent-node-updates` | Refuse what AIX cannot enforce; keep the AIX host-network grant from reaching Linux pods; limit the node agent's token |
| Role in `openshift-config` | The node agent reads the global pull secret, as the machine-config-daemon does |

AIX nodes carry `kubernetes.io/os=aix`, the role `node-role.kubernetes.io/aix`
(never `worker`) and the taint `os=aix:NoSchedule`.

## What works unchanged

- **The MCO** ignores AIX nodes. The machine-config-daemon DaemonSet selects
  `kubernetes.io/os: linux`, and a node in no pool is fine for `ListPools`.
  Cluster upgrades complete without waiting for AIX nodes.
- **Core DaemonSets stay off AIX nodes.** Every payload DaemonSet that
  tolerates all taints also selects `kubernetes.io/os: linux`:
  - networking: ovnkube-node, multus, whereabouts, network-metrics-daemon,
    network-check-target, iptables-alerter
  - DNS and image registry: node-resolver, node-ca
  - node management and monitoring: machine-config-daemon, node-exporter, tuned
  - cloud components: the AWS, Azure, GCP, Cinder and vSphere CSI node
    plugins, IBM PowerVS block, Azure cloud-node-manager

  The `os` label is what protects AIX nodes. The taint is a second layer.
- **The network operator does not degrade.** CNO status comes from its own
  DaemonSets' rollout. network-node-identity only governs `k8s.ovn.org/*`
  annotations, which AIX nodes never write.
- **Services and Routes in front of AIX pods.** OVN load-balances to an AIX
  host-network endpoint as an ordinary off-cluster address
  (`makeNodeRouterTargetIPs` only rewrites the *local* node's IPs). It routes
  out through the Linux node's gateway, so Linux pods, Routes and Ingress reach
  AIX workloads.
- **Monitoring** scrapes the AIX kubelet like any other (`/metrics`,
  `/metrics/cadvisor`, `/metrics/probes`), on port 10250 with a kubelet-serving
  certificate, which AMCO approves. The kubelet answers, but without CPU and
  memory figures of the node, pods or containers (see the gaps below). The
  CRI-O scrape is already limited to Linux nodes.
- **Cluster configuration** reaches AIX nodes through AMCO and is reapplied
  when it changes: CA rotation, mirrors, KubeletConfig, ContainerRuntimeConfig,
  the TLS profile and the pull secret.

## What to expect (known, harmless or mitigated)

| Behaviour | Effect | What to do |
|---|---|---|
| OVN allocates a pod subnet, node id and transit-switch IP to each AIX node (`no-hostsubnet-nodes` is hardcoded to `kubernetes.io/os=windows`, and only set when hybrid overlay is on) | One `hostPrefix` block of the cluster network per AIX node goes unused | Size `clusterNetwork` with the AIX nodes counted |
| Every Linux node's ovnkube-controller fails to add the AIX node as a remote zone (no chassis id). The failure is suppressed, logged at Info and retried | Log noise only; no OVN objects are created for the node, and nothing cluster-wide breaks | None |
| Alert `NodeWithoutOVNKubeNodePodRunning` (warning) fires for AIX nodes. Its rule excludes only `label_kubernetes_io_os="windows"` | One warning per AIX node | Silence it: matchers `alertname=NodeWithoutOVNKubeNodePodRunning`, `node=~"<your AIX node names>"`. Do not edit the platform rule |
| Pods with an EgressIP reach AIX endpoints SNATed to the EgressIP: the `node-ips` no-reroute set is built from `k8s.ovn.org/host-cidrs`, which AIX nodes lack and cannot set | Source address seen by AIX is the EgressIP | Allow the EgressIPs in any AIX-side firewall |
| `externalTrafficPolicy: Local` Services backed only by AIX pods | No local endpoints on Linux nodes | Use `Cluster` |
| NetworkPolicy and EgressFirewall do not apply to AIX pods (no OVN on the node) | `aix-host` pods are on the node's network; only the AIX host can filter it | Use AIX-side filtering; plan for it in the security review |
| Two payload DaemonSets tolerate everything and have no OS selector: OpenStack Manila `csi-nodeplugin-nfsplugin`, and IBM Cloud VPC `ibm-vpc-block-csi-node` (only when the node has `topology.kubernetes.io/region`/`zone`) | They could be scheduled onto an AIX node | The AIX kubelet refuses any pod that is not an AIX pod (`NotAIXPod`). On IBM Cloud VPC, do not set region/zone labels on AIX nodes |

## Gaps on the AIX side (ours to close)

- **Resource metrics.** The AIX kubelet answers `/stats/summary` and
  `/metrics/resource`, but reports only filesystem stats for the node: its CPU
  and memory are not collected yet. containerd-aix does report the CPU time and
  memory of containers, but the kubelet has not been tested with that. Until it
  is, expect that:
  - `oc adm top` and metrics-server show nothing for AIX nodes and pods;
  - HorizontalPodAutoscalers on AIX workloads have no data;
  - the kubelet cannot evict pods on memory pressure.

  Fixing this needs node statistics from libperfstat.
- **`oc exec` and `oc port-forward`** go through the kubelet's port 10250 to
  containerd-aix. Its side works on AIX 7.2, tested with a CRI client and not yet
  through a kubelet; exec probes and lifecycle hooks use the same calls.
  Port-forwarding works for `aix-host` pods only. There is no terminal support:
  `tty: true` is refused, and so are `oc rsh` and `oc exec -t`.
- **No network in `aix-wpar`.** A container there is not on the node's network,
  although its pod must set `hostNetwork: true`. Tested on AIX 7.2: a listener in
  a WPAR without an address cannot be reached from the node, and a running WPAR
  cannot be given the node's own address. So Services, Routes, probes over the
  network and the service proxy work with `aix-host` pods only.
- **Limits only in `aix-wpar`.** CPU and memory limits are enforced by the
  Workload Manager class of a container's WPAR. `aix-host` cannot enforce them,
  so they are refused there. Ephemeral-storage limits and `emptyDir` size limits
  are enforced in neither class and refused in both.
- **No isolation between `aix-host` pods.** They see each other's and the node's
  processes and SysV IPC, whatever `hostPID` and `hostIPC` say.
- **No seccomp, AppArmor or capability filters.** `RuntimeDefault` profiles are
  accepted, because most pods have them, but give no protection on AIX. Dropping
  capabilities is accepted for non-root users and refused for uid 0. The
  admission policy refuses what AIX cannot do (see the head of
  `manifests/12-aix-pod-admission-policy.yaml`), and containerd-aix refuses most
  of it again.
- **No graceful node shutdown.** The AIX kubelet does not notice that the node is
  going down, so a `KubeletConfig` that sets it is refused for AIX pools. Drain
  the node before a shutdown.
- **No end-to-end run yet.** Every component is unit tested and builds for
  AIX, and parts have run on AIX 7.2 in an emulator, but the whole join has not
  run against a live cluster, on any AIX.

## Limits that need changes outside AMCO

- **AIX pods on the pod network.** It would need CNO to accept a "not Linux"
  `no-hostsubnet-nodes` selector without hybrid overlay, and an AIX VXLAN or
  Geneve endpoint. Until then `aix-host` pods use the node's network, `aix-wpar`
  pods have none, and AIX → cluster Service traffic goes through AMCO's service gateway
  ([service-gateway.md](service-gateway.md)).
- **An alert rule keyed on "not Linux"** instead of "Windows". Silencing it
  covers this.
- **OS selectors on the Manila and IBM VPC CSI DaemonSets.** The AIX kubelet's
  refusal covers this.
- **`spec.os.name: aix`.** Upstream Kubernetes accepts only `linux` and
  `windows`, so AIX pods leave it unset and are admitted as if Linux pods. The
  `aix-pods` policy makes up the difference.

## Support boundary

Red Hat supports the cluster. Its configuration stays within what Red Hat
documents, and AMCO is an add-on operator like any partner operator. The AIX
nodes and everything on them (kubelet, containerd-aix, AMCO) are supported by
Reuna. Bring the AIX node list to your Red Hat account team early: for issues
that don't involve AIX nodes, nothing should be different.

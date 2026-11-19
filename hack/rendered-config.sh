#!/usr/bin/env bash
#
# Prints the rendered configuration an AIX pool's nodes should run, for
# seeding a node before its kubelet first starts (docs/joining-aix-nodes.md):
#
#   hack/rendered-config.sh [POOL] > rendered.json
#   # on the node:  amco-agent apply -f rendered.json --no-restart
#
# The node's kubelet then registers with the cluster's configuration (CAs,
# mirrors, cluster DNS, the os=aix taint) from its first start.
set -euo pipefail

ns=${NAMESPACE:-aix-machine-config-operator}
pool=${1:-aix}
name=$(oc get aixconfigpool "$pool" -o jsonpath='{.status.renderedConfig}')
[ -n "$name" ] || { echo "AIXConfigPool $pool has no rendered config yet (see its RenderDegraded condition)" >&2; exit 1; }
oc get configmap -n "$ns" "$name" -o jsonpath='{.data.config\.json}'

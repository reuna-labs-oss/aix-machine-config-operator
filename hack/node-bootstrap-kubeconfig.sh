#!/usr/bin/env bash
#
# Writes the kubelet bootstrap kubeconfig for AIX nodes: the
# aix-node-bootstrapper token (manifests/08-node-bootstrapper.yaml), the
# cluster's internal API endpoint and the API server serving CA bundle, which
# are what the MCO puts in an RHCOS node's bootstrap kubeconfig. Run with
# cluster-admin `oc`.
#
#   hack/node-bootstrap-kubeconfig.sh > bootstrap-kubeconfig
#
# The kubelet uses it once, to request its first client certificate; AMCO
# approves that only for names in the aix-instances ConfigMap. Delete the
# Secret aix-node-bootstrapper-token after your nodes have joined.
set -euo pipefail

ns=${NAMESPACE:-aix-machine-config-operator}
sa=aix-node-bootstrapper
secret=aix-node-bootstrapper-token

for _ in $(seq 30); do
	token=$(oc get secret -n "$ns" "$secret" -o jsonpath='{.data.token}' 2>/dev/null | base64 -d)
	[ -n "$token" ] && break
	sleep 1
done
[ -n "${token:-}" ] || { echo "token was not populated for secret $ns/$secret (apply manifests/ first)" >&2; exit 1; }

# kubeAPIServerServingCAData is base64 in the API, which is what the
# kubeconfig wants.
ca=$(oc get controllerconfig machine-config-controller -o jsonpath='{.spec.kubeAPIServerServingCAData}')
[ -n "$ca" ] || { echo "ControllerConfig has no kubeAPIServerServingCAData" >&2; exit 1; }
server=$(oc get infrastructure cluster -o jsonpath='{.status.apiServerInternalURI}' 2>/dev/null || true)
[ -n "$server" ] || server=$(oc whoami --show-server)
# SERVER overrides the endpoint, for nodes (or tests) that reach the API
# server under another name.
server=${SERVER:-$server}

cat <<KUBECONFIG
apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: ${server}
    certificate-authority-data: ${ca}
users:
- name: kubelet-bootstrap
  user:
    token: ${token}
contexts:
- name: kubelet-bootstrap
  context:
    cluster: cluster
    user: kubelet-bootstrap
current-context: kubelet-bootstrap
KUBECONFIG

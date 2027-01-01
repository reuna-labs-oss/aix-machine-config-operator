#!/usr/bin/env bash
#
# End-to-end test of AMCO's cluster side against a real OpenShift cluster
# (OpenShift Local / CRC, or any cluster where you are cluster-admin). No AIX
# hardware is needed: the test plays the AIX kubelet's part with a real node
# identity. It bootstraps through AMCO's CSR approver, registers a Node with
# kubernetes.io/os=aix, and runs the real amco-agent on this machine against
# a scratch root.
#
#   oc login ... (cluster-admin)
#   hack/e2e/run.sh            # build, deploy, test, clean up the test objects
#   KEEP=1 hack/e2e/run.sh     # leave the test objects for inspection
#   SKIP_BUILD=1 ...           # reuse the image built by a previous run
#   UNINSTALL=1 ...            # also remove AMCO itself at the end
#
# What it checks:
#   - the operator deploys and renders the AIX pool from the cluster's real
#     ControllerConfig;
#   - CSR approval: unlisted names stay pending; a listed name is approved
#     as soon as it is listed; the bootstrap token cannot take over an
#     existing (Linux) node; serving SANs are bounded by aix-instances;
#     renewals by the node itself;
#   - registration: the node gets the aix role and the os=aix taint;
#   - rollout: the real agent applies the rendered config and the pull secret,
#     and the pool reports the node updated;
#   - admission: the aix-restricted SCC and the aix-pods policy, in
#     OpenShift's real admission chain, including pod security admission;
#   - the service gateway: cluster DNS through the tunnel with the node's
#     certificate, refusal of non-Service destinations and foreign certs;
#   - that the cluster's operators are no less healthy than before.
set -uo pipefail

cd "$(dirname "$0")/../.."
REPO=$PWD
NS=aix-machine-config-operator
TNS=aix-e2e
NODE=aix-e2e-1
NODE_IP=10.88.0.11
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/amco-e2e.XXXXXX")}
mkdir -p "$WORK"
SERVER=$(oc whoami --show-server)
export SERVER

pass=0 fail=0
declare -a failures=() bg=()
ok()   { pass=$((pass + 1)); printf '  \033[32mPASS\033[0m %s\n' "$1"; }
bad()  { fail=$((fail + 1)); failures+=("$1"); printf '  \033[31mFAIL\033[0m %s\n' "$1"; [ -n "${2:-}" ] && printf '       %s\n' "$2"; }
step() { printf '\n== %s\n' "$1"; }
die()  { echo "fatal: $*" >&2; exit 2; }

# wait_for SECONDS CMD...: retries CMD until it succeeds.
wait_for() {
	local t=$1; shift
	for _ in $(seq "$t"); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done
	return 1
}

cleanup() {
	for p in "${bg[@]}"; do kill "$p" 2>/dev/null; done
	[ "${KEEP:-0}" = 1 ] && { echo; echo "KEEP=1: left the test objects; scratch dir $WORK"; return; }
	echo; echo "cleaning up"
	oc delete node "$NODE" --ignore-not-found >/dev/null 2>&1
	oc delete ns "$TNS" --ignore-not-found --wait=false >/dev/null 2>&1
	[ -f "$WORK/csrs" ] && xargs oc delete csr --ignore-not-found <"$WORK/csrs" >/dev/null 2>&1
	oc -n "$NS" patch configmap aix-instances --type json -p '[{"op":"remove","path":"/data/'"$NODE"'"}]' >/dev/null 2>&1
	if [ "${UNINSTALL:-0}" = 1 ]; then
		oc delete -f manifests/ --ignore-not-found >/dev/null 2>&1
		oc delete ns "$NS" --ignore-not-found --wait=false >/dev/null 2>&1
	fi
	rm -rf "${WORK:?}"
}
trap cleanup EXIT

command -v oc >/dev/null || die "oc not found (eval \$(crc oc-env))"
command -v openssl >/dev/null || die "openssl not found"
command -v jq >/dev/null || die "jq not found"
oc auth can-i '*' '*' --all-namespaces >/dev/null 2>&1 || die "need cluster-admin (oc login -u kubeadmin)"

step "cluster"
oc get clusterversion version -o jsonpath='{.status.desired.version}{"\n"}'
ARCH=$(oc get nodes -o jsonpath='{.items[0].status.nodeInfo.architecture}')
LINUX_NODE=$(oc get nodes -l kubernetes.io/os=linux -o jsonpath='{.items[0].metadata.name}')
KUBE_VERSION=$(oc get --raw /version | jq -r .gitVersion | sed -E 's/^(v[0-9]+\.[0-9]+\.[0-9]+).*/\1/')
echo "node arch $ARCH, Linux node $LINUX_NODE, API server $KUBE_VERSION, scratch $WORK"
oc get co -o json | jq -r '.items[] | select(any(.status.conditions[]; .type=="Degraded" and .status=="True")) | .metadata.name' | sort >"$WORK/degraded-before"

# ---------------------------------------------------------------------------
step "build and deploy AMCO"
oc apply -f manifests/00-namespace.yaml >/dev/null
IMG=image-registry.openshift-image-registry.svc:5000/$NS/amco:latest
if [ "${SKIP_BUILD:-0}" != 1 ]; then
	GOOS=linux GOARCH=$ARCH make operator gateway >/dev/null || die "build failed"
	mkdir -p "$WORK/image"
	cp "_output/linux/$ARCH/aix-machine-config-operator" "_output/linux/$ARCH/aix-service-gateway" "$WORK/image/"
	cat >"$WORK/image/Dockerfile" <<-'EOF'
	FROM registry.access.redhat.com/ubi9/ubi-minimal:latest
	COPY aix-machine-config-operator aix-service-gateway /usr/bin/
	USER 65532:65532
	ENTRYPOINT ["/usr/bin/aix-machine-config-operator"]
	EOF
	oc -n "$NS" get bc amco >/dev/null 2>&1 || oc -n "$NS" new-build --binary --strategy=docker --name=amco >/dev/null
	oc -n "$NS" start-build amco --from-dir="$WORK/image" --wait >/dev/null || die "in-cluster image build failed (oc -n $NS logs bc/amco)"
fi
oc apply -f manifests/01-crd.yaml >/dev/null
oc wait --for condition=established --timeout=60s crd/aixconfigpools.amco.reuna-labs.io >/dev/null
make manifests IMAGE="$IMG" >/dev/null || die "make manifests failed"
if out=$(oc apply -f _output/manifests 2>&1); then ok "all manifests apply"; else bad "all manifests apply" "$out"; fi
if oc -n "$NS" rollout status deploy/aix-machine-config-operator --timeout=180s >/dev/null; then ok "operator rolls out"; else bad "operator rolls out" "$(oc -n "$NS" logs deploy/aix-machine-config-operator --tail=20 2>&1)"; fi

# ---------------------------------------------------------------------------
step "rendering"
pool_rendered() { [ -n "$(oc get aixconfigpool aix -o jsonpath='{.status.renderedConfig}')" ]; }
if wait_for 120 pool_rendered; then
	ok "pool aix renders from the cluster's ControllerConfig"
	RENDERED=$(oc get aixconfigpool aix -o jsonpath='{.status.renderedConfig}')
	oc -n "$NS" get cm "$RENDERED" -o jsonpath='{.data.config\.json}' >"$WORK/rendered.json"
	kc=$(jq -r '.files[] | select(.path=="/etc/kubernetes/kubelet.conf") | .contents' "$WORK/rendered.json")
	dns=$(oc get svc -n openshift-dns dns-default -o jsonpath='{.spec.clusterIP}')
	grep -q "$dns" <<<"$kc" && ok "kubelet.conf carries the cluster DNS IP ($dns)" || bad "kubelet.conf carries the cluster DNS IP"
	grep -q "value: aix" <<<"$kc" && ok "kubelet.conf registers with the os=aix taint" || bad "kubelet.conf registers with the os=aix taint"
	jq -e '.files[] | select(.path=="/etc/containerd/conf.d/10-amco-runtimes.toml")' "$WORK/rendered.json" >/dev/null &&
		ok "containerd runtime handlers rendered" || bad "containerd runtime handlers rendered"
	jq -r '.status.warnings[]?' <(oc get aixconfigpool aix -o json) | sed 's/^/       warning: /'
else
	bad "pool aix renders" "$(oc get aixconfigpool aix -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.message}{"\n"}{end}')"
fi

# ---------------------------------------------------------------------------
step "CSR approval"
hack/node-bootstrap-kubeconfig.sh >"$WORK/bootstrap.kubeconfig" 2>"$WORK/err" || bad "bootstrap kubeconfig" "$(cat "$WORK/err")"
if oc --kubeconfig "$WORK/bootstrap.kubeconfig" auth can-i create certificatesigningrequests >/dev/null 2>&1; then
	ok "bootstrap kubeconfig authenticates (CA from ControllerConfig verifies the API server)"
else
	bad "bootstrap kubeconfig authenticates" "$(oc --kubeconfig "$WORK/bootstrap.kubeconfig" auth can-i create certificatesigningrequests 2>&1 | tail -2)"
fi

# mkcsr NAME CN [SAN] -> $WORK/NAME.key, $WORK/NAME.csr
mkcsr() {
	openssl ecparam -name prime256v1 -genkey -noout -out "$WORK/$1.key" 2>/dev/null
	local san=()
	[ -n "${3:-}" ] && san=(-addext "subjectAltName=$3")
	openssl req -new -key "$WORK/$1.key" -subj "/O=system:nodes/CN=$2" "${san[@]}" -out "$WORK/$1.csr" 2>/dev/null
}
# submit KUBECONFIG NAME SIGNER USAGE -> prints the CSR object name
submit() {
	local name
	name=$(oc --kubeconfig "$1" create -o jsonpath='{.metadata.name}' -f - <<-EOF
	apiVersion: certificates.k8s.io/v1
	kind: CertificateSigningRequest
	metadata: {generateName: aix-e2e-}
	spec:
	  request: $(base64 <"$WORK/$2.csr" | tr -d '\n')
	  signerName: $3
	  usages: [digital signature, $4]
	EOF
	) || return 1
	echo "$name" >>"$WORK/csrs"
	echo "$name"
}
approved() { [ "$(oc get csr "$1" -o jsonpath='{.status.conditions[?(@.type=="Approved")].status}')" = True ]; }
issued()   { [ -n "$(oc get csr "$1" -o jsonpath='{.status.certificate}')" ]; }
expect_pending() { # NAME CSR
	sleep 10
	if approved "$2"; then bad "$1" "CSR $2 was approved"; else ok "$1"; fi
}
expect_approved() { # NAME CSR
	if wait_for 60 approved "$2" && wait_for 60 issued "$2"; then ok "$1"; else bad "$1" "CSR $2: $(oc get csr "$2" -o jsonpath='{.status.conditions}')"; fi
}
CLIENT=kubernetes.io/kube-apiserver-client-kubelet
SERVING=kubernetes.io/kubelet-serving

oc -n "$NS" patch configmap aix-instances --type json -p '[{"op":"remove","path":"/data/'"$NODE"'"}]' >/dev/null 2>&1
mkcsr client1 "system:node:$NODE"
c1=$(submit "$WORK/bootstrap.kubeconfig" client1 $CLIENT "client auth") || bad "submit bootstrap CSR"
expect_pending "bootstrap CSR for an unlisted name stays pending" "$c1"
oc -n "$NS" patch configmap aix-instances --type merge -p '{"data":{"'"$NODE"'":"'"$NODE_IP"'"}}' >/dev/null
expect_approved "the same CSR is approved once the name is listed" "$c1"

oc -n "$NS" patch configmap aix-instances --type merge -p '{"data":{"'"$LINUX_NODE"'":""}}' >/dev/null
mkcsr takeover "system:node:$LINUX_NODE"
ct=$(submit "$WORK/bootstrap.kubeconfig" takeover $CLIENT "client auth")
expect_pending "bootstrap token cannot take over an existing Linux node, even if listed" "$ct"
oc -n "$NS" patch configmap aix-instances --type json -p '[{"op":"remove","path":"/data/'"$LINUX_NODE"'"}]' >/dev/null

oc get csr "$c1" -o jsonpath='{.status.certificate}' | base64 -d >"$WORK/node.crt"
cat >"$WORK/node.kubeconfig" <<-EOF
apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: $SERVER, certificate-authority-data: $(awk '/certificate-authority-data:/ {print $2; exit}' "$WORK/bootstrap.kubeconfig")}
users:
- name: n
  user: {client-certificate-data: $(base64 <"$WORK/node.crt" | tr -d '\n'), client-key-data: $(base64 <"$WORK/client1.key" | tr -d '\n')}
contexts:
- name: n
  context: {cluster: c, user: n}
current-context: n
EOF
who=$(oc --kubeconfig "$WORK/node.kubeconfig" whoami 2>&1)
[ "$who" = "system:node:$NODE" ] && ok "the issued certificate authenticates as system:node:$NODE" || bad "issued certificate authenticates" "$who"

# ---------------------------------------------------------------------------
step "registration (as the AIX kubelet would)"
oc --kubeconfig "$WORK/node.kubeconfig" create -f - >/dev/null <<-EOF || bad "node creates its own Node object"
apiVersion: v1
kind: Node
metadata:
  name: $NODE
  labels: {kubernetes.io/os: aix, kubernetes.io/arch: ppc64, kubernetes.io/hostname: $NODE}
spec:
  taints: [{key: os, value: aix, effect: NoSchedule}]
status:
  addresses: [{type: InternalIP, address: $NODE_IP}, {type: Hostname, address: $NODE}]
  nodeInfo: {kubeletVersion: $KUBE_VERSION, operatingSystem: aix, architecture: ppc64, containerRuntimeVersion: "containerd://2.2.0-aix", kernelVersion: "7.3", osImage: "AIX 7.3", kubeProxyVersion: "", machineID: "", systemUUID: "", bootID: ""}
EOF
role() { oc get node "$NODE" -o jsonpath='{.metadata.labels}' | jq -e 'has("node-role.kubernetes.io/aix")'; }
wait_for 60 role && ok "AMCO gives the node the aix role" || bad "AMCO gives the node the aix role"
oc get node "$NODE" -o json | jq -e '.spec.taints[] | select(.key=="os" and .value=="aix" and .effect=="NoSchedule")' >/dev/null &&
	ok "node carries os=aix:NoSchedule" || bad "node carries os=aix:NoSchedule"
oc get node "$NODE" -o jsonpath='{.metadata.labels}' | jq -e 'has("node-role.kubernetes.io/worker") | not' >/dev/null &&
	ok "node is not in the MCO's worker pool" || bad "node is not in the MCO's worker pool"

mkcsr serving1 "system:node:$NODE" "DNS:$NODE,IP:$NODE_IP"
cs=$(submit "$WORK/node.kubeconfig" serving1 $SERVING "server auth") || bad "node submits serving CSR"
expect_approved "serving CSR with listed SANs is approved" "$cs"
mkcsr serving2 "system:node:$NODE" "DNS:$NODE,IP:10.88.0.99"
cs2=$(submit "$WORK/node.kubeconfig" serving2 $SERVING "server auth")
expect_pending "serving CSR with an unlisted IP stays pending" "$cs2"
mkcsr renew "system:node:$NODE"
cr=$(submit "$WORK/node.kubeconfig" renew $CLIENT "client auth")
expect_approved "client certificate renewal by the node is approved" "$cr"

# ---------------------------------------------------------------------------
step "rollout (real amco-agent, scratch root)"
# Nobody else posts the node's status; AMCO finishes an update only when the
# node is Ready.
heartbeat() {
	while :; do
		oc --kubeconfig "$WORK/node.kubeconfig" patch node "$NODE" --subresource=status -p \
			'{"status":{"conditions":[{"type":"Ready","status":"True","reason":"AMCOe2e","message":"posted by hack/e2e/run.sh","lastHeartbeatTime":"'"$(date -u +%Y-%m-%dT%H:%M:%SZ)"'"}]}}' >/dev/null 2>&1
		sleep 10
	done
}
heartbeat &
bg+=($!)
hack/agent-kubeconfig.sh >"$WORK/agent.kubeconfig" 2>"$WORK/err" || bad "agent kubeconfig" "$(cat "$WORK/err")"
go build -o "$WORK/amco-agent" ./cmd/amco-agent || die "agent build failed"
mkdir -p "$WORK/root"
"$WORK/amco-agent" run --node-name "$NODE" --kubeconfig "$WORK/agent.kubeconfig" --root "$WORK/root" \
	--no-restart --interval 10s --v=2 >"$WORK/agent.log" 2>&1 &
bg+=($!)
done_state() {
	local j; j=$(oc get node "$NODE" -o json)
	[ "$(jq -r '.metadata.annotations["amco.reuna-labs.io/state"]' <<<"$j")" = Done ] &&
		[ "$(jq -r '.metadata.annotations["amco.reuna-labs.io/currentConfig"]' <<<"$j")" = "$(jq -r '.metadata.annotations["amco.reuna-labs.io/desiredConfig"]' <<<"$j")" ]
}
if wait_for 180 done_state; then ok "agent applies the pool's config and reports Done"; else
	bad "agent applies the pool's config and reports Done" "$(tail -5 "$WORK/agent.log"; oc get node "$NODE" -o jsonpath='{.metadata.annotations}')"; fi
[ -s "$WORK/root/etc/kubernetes/kubelet.conf" ] && ok "kubelet.conf written" || bad "kubelet.conf written"
ps=$WORK/root/var/lib/kubelet/config.json
if [ -s "$ps" ] && jq -e '.auths' "$ps" >/dev/null && [ "$(stat -f %Lp "$ps" 2>/dev/null || stat -c %a "$ps")" = 600 ]; then
	ok "pull secret synced to /var/lib/kubelet/config.json (0600)"
else bad "pull secret synced" "$(grep -i pull "$WORK/agent.log" | tail -3)"; fi
updated() { [ "$(oc get aixconfigpool aix -o jsonpath='{.status.updatedMachineCount}')" -ge 1 ]; }
wait_for 60 updated && ok "pool counts the node as updated" || bad "pool counts the node as updated" "$(oc get aixconfigpool aix -o jsonpath='{.status}')"
uncordoned() { [ "$(oc get node "$NODE" -o jsonpath='{.spec.unschedulable}')" != true ]; }
wait_for 60 uncordoned && ok "node uncordoned after the update" || bad "node uncordoned after the update"

# ---------------------------------------------------------------------------
step "admission (SCC + aix-pods policy, server-side dry run)"
oc create ns "$TNS" >/dev/null 2>&1
oc -n "$TNS" create sa app >/dev/null 2>&1
oc -n "$TNS" create sa tester >/dev/null 2>&1
oc adm policy add-scc-to-user aix-restricted -z app -n "$TNS" >/dev/null
oc -n "$TNS" create rolebinding tester-edit --clusterrole=edit --serviceaccount="$TNS:tester" >/dev/null 2>&1
AS=(--as="system:serviceaccount:$TNS:tester")
# Let the namespace's SCC annotations and pod security labels settle.
wait_for 30 sh -c "oc get ns $TNS -o jsonpath='{.metadata.annotations}' | grep -q sa.scc.uid-range"
# OpenShift's pod security label synchronizer should notice the host-network
# grant and relax the namespace's pod security labels.
wait_for 60 sh -c "oc get ns $TNS -o jsonpath='{.metadata.labels}' | grep -q 'pod-security.kubernetes.io/warn\":\"privileged'" ||
	echo "       note: pod security labels were not relaxed to privileged within 60s"
echo "       namespace labels: $(oc get ns "$TNS" -o jsonpath='{.metadata.labels}')"

# pod NAME RUNTIMECLASS HOSTNETWORK [extra container securityContext JSON] [pod securityContext JSON]
pod() {
	local csc=${4:-'{}'} psc=${5:-'{}'}
	jq -n --arg n "$1" --arg rc "$2" --argjson hn "$3" --argjson csc "$csc" --argjson psc "$psc" '{
		apiVersion: "v1", kind: "Pod", metadata: {name: $n},
		spec: ({serviceAccountName: "app", hostNetwork: $hn, securityContext: $psc,
			containers: [{name: "c", image: "registry.access.redhat.com/ubi9/ubi-minimal:latest", securityContext: $csc}]}
			+ (if $rc == "" then {} else {runtimeClassName: $rc} end))}'
}
admit() { # NAME JSON -> stdout: admitted object; returns status
	oc -n "$TNS" "${AS[@]}" create --dry-run=server -o json -f - <<<"$2" 2>"$WORK/adm.err"
}
expect_admit() { # NAME JSON [SCC]
	local out; out=$(admit "$1" "$2")
	if [ $? -ne 0 ]; then bad "$1" "$(cat "$WORK/adm.err")"; return; fi
	local scc; scc=$(jq -r '.metadata.annotations["openshift.io/scc"]' <<<"$out")
	if [ -n "${3:-}" ] && [ "$scc" != "$3" ]; then bad "$1" "admitted under SCC $scc, want $3"; return; fi
	ok "$1 (SCC $scc)"
	echo "$out" >"$WORK/last-admitted.json"
}
expect_deny() { # NAME JSON SUBSTRING
	if admit "$1" "$2" >/dev/null; then bad "$1" "was admitted"; return; fi
	if grep -q "$3" "$WORK/adm.err"; then ok "$1"; else bad "$1" "denied, but not for '$3': $(cat "$WORK/adm.err")"; fi
}

expect_admit "AIX pod (aix-wpar, hostNetwork) is admitted" "$(pod wpar aix-wpar true)" aix-restricted
jq -e '.spec.nodeSelector["kubernetes.io/os"]=="aix" and any(.spec.tolerations[]; .key=="os" and .value=="aix")' "$WORK/last-admitted.json" >/dev/null &&
	ok "RuntimeClass injects the AIX node selector and toleration" || bad "RuntimeClass injects the AIX node selector and toleration"
expect_deny "Linux pod cannot use the aix-restricted host network" "$(pod linuxhn "" true)" "aix-restricted SCC"
expect_deny "AIX pod without hostNetwork is refused" "$(pod nohn aix-wpar false)" "hostNetwork"
expect_deny "aix-host pod without runAsGroup is refused" "$(pod host1 aix-host true)" "runAsGroup"
expect_admit "aix-host pod with runAsGroup is admitted" "$(pod host2 aix-host true '{}' '{"runAsGroup": 5000}')" aix-restricted
limited() { jq '.spec.containers[0].resources.limits = {cpu: "1", memory: "1Gi"}' <<<"$1"; }
expect_admit "aix-wpar pod with CPU and memory limits is admitted" "$(limited "$(pod lim1 aix-wpar true)")" aix-restricted
expect_deny "aix-host pod with CPU and memory limits is refused" "$(limited "$(pod lim2 aix-host true '{}' '{"runAsGroup": 5000}')")" "CPU and memory limits"
expect_deny "privileged AIX pod is refused" "$(pod priv aix-wpar true '{"privileged": true}')" "rivileged"
expect_admit "ordinary Linux pod is unaffected" "$(pod linux "" false)" restricted-v2

# ---------------------------------------------------------------------------
step "service gateway"
if oc -n "$NS" rollout status deploy/aix-service-gateway --timeout=180s >/dev/null; then ok "gateway rolls out (service-CA certificate mounted)"
else bad "gateway rolls out" "$(oc -n "$NS" get pods -l app=aix-service-gateway 2>&1; oc -n "$NS" logs deploy/aix-service-gateway --tail=20 2>&1)"; fi
oc -n "$NS" port-forward svc/aix-service-gateway 18443:443 >"$WORK/pf.log" 2>&1 &
bg+=($!)
sleep 3
oc -n "$NS" get cm openshift-service-ca.crt -o jsonpath='{.data.service-ca\.crt}' >"$WORK/service-ca.crt"
DNS_IP=$(oc get svc -n openshift-dns dns-default -o jsonpath='{.spec.clusterIP}')
go build -o "$WORK/gwprobe" ./hack/e2e/gwprobe || die "gwprobe build failed"
if out=$("$WORK/gwprobe" -gateway 127.0.0.1:18443 -ca "$WORK/service-ca.crt" -cert "$WORK/node.crt" -key "$WORK/client1.key" \
	-dns "$DNS_IP" -refuse "$NODE_IP:22" 2>&1); then
	ok "cluster DNS through the gateway with the node's certificate; non-Service destination refused"
	sed 's/^/       /' <<<"$out"
else bad "gateway tunnel" "$out"; fi
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 -subj "/O=system:nodes/CN=system:node:$NODE" \
	-keyout "$WORK/forged.key" -out "$WORK/forged.crt" 2>/dev/null
if out=$("$WORK/gwprobe" -gateway 127.0.0.1:18443 -ca "$WORK/service-ca.crt" -cert "$WORK/forged.crt" -key "$WORK/forged.key" \
	-dns "$DNS_IP" -expect-refused 2>&1); then ok "a self-signed node certificate is refused"; else bad "forged certificate refused" "$out"; fi

# ---------------------------------------------------------------------------
step "cluster health"
oc get co -o json | jq -r '.items[] | select(any(.status.conditions[]; .type=="Degraded" and .status=="True")) | .metadata.name' | sort >"$WORK/degraded-after"
newly=$(comm -13 "$WORK/degraded-before" "$WORK/degraded-after")
[ -z "$newly" ] && ok "no cluster operator became Degraded" || bad "no cluster operator became Degraded" "$newly"
skew=$(oc get kubeapiserver cluster -o json | jq -r '.status.conditions[] | select(.type=="KubeletMinorVersionUpgradeable") | "\(.status) \(.reason // "")"')
echo "       KubeletMinorVersionUpgradeable: $skew"
[[ "$skew" == True* ]] && ok "kubelet version-skew check accepts the AIX node" || bad "kubelet version-skew check accepts the AIX node" "$skew"

echo
echo "passed $pass, failed $fail"
for f in "${failures[@]}"; do echo "  - $f"; done
[ "$fail" -eq 0 ]

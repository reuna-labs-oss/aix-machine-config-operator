#!/usr/bin/sh
#
# Registers the AIX kubelet as the SRC subsystem "kubelet" (group
# "kubernetes", alongside containerd and amco-agent) and starts it at boot from
# /etc/inittab. Run as root on the AIX node, after amco-agent has seeded
# /etc/kubernetes/kubelet.conf (docs/joining-aix-nodes.md).
#
#   install-kubelet.sh -b ./kubelet -k ./bootstrap-kubeconfig -i NODE_IP [-n NODE_NAME] [-- EXTRA_ARGS]
#   install-kubelet.sh -u
#
#   -b  kubelet binary (reuna-labs-oss/kubernetes-aix, GOOS=aix GOARCH=ppc64)
#   -k  bootstrap kubeconfig (hack/node-bootstrap-kubeconfig.sh)
#   -i  the node IP the kubelet reports; it must be listed for this node in
#       the aix-instances ConfigMap or its serving certificate is not approved
#   -n  node name (default: the host name in lower case); must be the
#       aix-instances key
#   -u  uninstall: stop and remove the subsystem, and delete what identifies
#       the node to the cluster (kubeconfigs and certificates). A
#       kubelet that finds them never uses a new bootstrap kubeconfig, so the
#       node could not join another cluster. Other files are left in place.
set -eu

BIN_DIR=/opt/kubernetes/bin
BIN=$BIN_DIR/kubelet
START=$BIN_DIR/start-kubelet
CONF=/etc/kubernetes/kubelet.conf
BOOTSTRAP=/etc/kubernetes/bootstrap-kubeconfig
KUBECONFIG_PATH=/var/lib/kubelet/kubeconfig
CERT_DIR=/var/lib/kubelet/pki
LOG=/var/log/kubelet.log
SUBSYS=kubelet
GROUP=kubernetes
# Seconds to stop in before it is killed.
STOP_TIMEOUT=60

binary=""
bootstrap=""
ip=""
node=$(hostname | tr '[:upper:]' '[:lower:]')
uninstall=0
while getopts "b:k:i:n:u" opt; do
	case $opt in
	b) binary=$OPTARG ;;
	k) bootstrap=$OPTARG ;;
	i) ip=$OPTARG ;;
	n) node=$OPTARG ;;
	u) uninstall=1 ;;
	*) sed -n '3,21p' "$0"; exit 2 ;;
	esac
done
shift $((OPTIND - 1))
[ "${1:-}" = "--" ] && shift
# "$*" without arguments is an error under set -u in AIX's ksh.
extra=""
[ $# -eq 0 ] || extra="$*"

if [ "$(uname -s)" != "AIX" ]; then
	echo "this script must run on the AIX node" >&2
	exit 1
fi

# Stop and delete the subsystem. rmssys accepts one that is still stopping, but
# then SRC does not start its successor (and startsrc exits with 0), so wait.
remove_subsystem() {
	lssrc -s $SUBSYS >/dev/null 2>&1 || return 0
	stopsrc -s $SUBSYS >/dev/null 2>&1 || true
	i=0
	until lssrc -s $SUBSYS | grep inoperative >/dev/null; do
		[ $i -eq $STOP_TIMEOUT ] && stopsrc -f -s $SUBSYS >/dev/null 2>&1
		[ $i -lt $((STOP_TIMEOUT + 30)) ] || { echo "$SUBSYS does not stop" >&2; exit 1; }
		sleep 1
		i=$((i + 1))
	done
	rmssys -s $SUBSYS
}

start_subsystem() {
	startsrc -s $SUBSYS
	sleep 3
	lssrc -s $SUBSYS
	lssrc -s $SUBSYS | grep active >/dev/null || { echo "$SUBSYS did not stay up; see $LOG" >&2; exit 1; }
}

if [ $uninstall -eq 1 ]; then
	rmitab $SUBSYS >/dev/null 2>&1 || true
	remove_subsystem
	rm -f $BOOTSTRAP $KUBECONFIG_PATH
	rm -rf $CERT_DIR
	echo "removed SRC subsystem $SUBSYS, its inittab entry and the node's credentials ($BIN and other files left in place)"
	exit 0
fi

[ -n "$binary" ] && [ -n "$bootstrap" ] && [ -n "$ip" ] || { echo "-b, -k and -i are required" >&2; exit 2; }
[ -f $CONF ] || { echo "$CONF is missing: seed the node with 'amco-agent apply -f rendered.json --no-restart' first" >&2; exit 1; }

mkdir -p $BIN_DIR /etc/kubernetes $CERT_DIR
chmod 0700 $CERT_DIR
cp "$binary" $BIN.new
chmod 0755 $BIN.new
mv $BIN.new $BIN
cp "$bootstrap" $BOOTSTRAP
chmod 0600 $BOOTSTRAP
if [ -f $KUBECONFIG_PATH ]; then
	echo "keeping the identity of this node in $KUBECONFIG_PATH; to join another cluster, run $0 -u first"
fi

# After a crash of the node, containerd first removes what is left of its
# containers, which can take minutes. The kubelet does not wait for it: it exits,
# and after a few times SRC does not start it again. So wait here. exec keeps the
# PID, by which amco-agent recognizes a kubelet that exits right after its start.
# SRC would empty the log at each start, and stdout and stderr would overwrite
# each other in it; so open it here and keep the one before.
cat >$START.new <<'SCRIPT'
#!/usr/bin/sh
log=/var/log/kubelet.log
[ ! -f $log ] || mv $log $log.old
exec >>$log 2>&1
socket=/var/run/containerd/containerd.sock
i=0
until /usr/bin/perl -MIO::Socket::UNIX -e 'exit !IO::Socket::UNIX->new(Peer => shift)' $socket; do
	[ $((i % 30)) -eq 0 ] && echo "$(date): waiting for containerd to listen on $socket"
	i=$((i + 1))
	sleep 2
done
exec "$@"
SCRIPT
chmod 0755 $START.new
mv $START.new $START

args="$BIN --config=$CONF --bootstrap-kubeconfig=$BOOTSTRAP --kubeconfig=$KUBECONFIG_PATH --cert-dir=$CERT_DIR --node-ip=$ip --hostname-override=$node --v=2"
[ -n "$extra" ] && args="$args $extra"

#   -S -n 15 -f 9   SIGTERM to stop, SIGKILL to force
#   -w              a minute to shut down before SIGKILL
#   -R              restart on abnormal exit
#   -Q              single instance
remove_subsystem
mkssys -s $SUBSYS -G $GROUP -p $START -a "$args" -u 0 \
	-S -n 15 -f 9 -w $STOP_TIMEOUT -R -Q \
	-i /dev/null -o /dev/null -e /dev/null

# Start at boot once TCP/IP is up, after containerd's entry if it has one.
entry="$SUBSYS:2:once:/usr/bin/startsrc -s $SUBSYS >/dev/console 2>&1"
after=rctcpip
lsitab containerd >/dev/null 2>&1 && after=containerd
if lsitab $SUBSYS >/dev/null 2>&1; then
	chitab "$entry"
else
	mkitab -i $after "$entry"
fi

start_subsystem
echo "kubelet registered as SRC subsystem $SUBSYS for node $node ($ip); log: $LOG"
echo "watch it join with: oc get csr -w ; oc get node $node"

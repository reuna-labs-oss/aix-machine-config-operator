#!/usr/bin/sh
#
# Installs the AIX service proxy ("amco-agent proxy") as the SRC subsystem
# "aix-service-proxy" (group "kubernetes") and starts it at boot from
# /etc/inittab. It makes the cluster's ClusterIP Services, including cluster
# DNS, reachable from this node through the aix-service-gateway; see
# docs/service-gateway.md. Run as root on the AIX node, after
# install-agent.sh (it reuses the amco-agent binary and kubeconfig).
#
#   install-service-proxy.sh [-b ./amco-agent] [-k ./kubeconfig] [-c CERT] [-- EXTRA_PROXY_ARGS]
#   install-service-proxy.sh -u
#
#   -b  amco-agent binary to install (default: keep the installed one)
#   -k  kubeconfig for the amco-agent service account (default: keep the
#       installed /etc/amco/kubeconfig)
#   -c  combined PEM client certificate and key (default: the kubelet's
#       /var/lib/kubelet/pki/kubelet-client-current.pem)
#   -u  uninstall: stop and remove the subsystem, then remove the lo0
#       aliases the proxy added (files are left in place)
#
# Everything after "--" is appended to the proxy arguments, e.g. "-- --v=4".
set -eu

BIN_DIR=/opt/amco/bin
BIN=$BIN_DIR/amco-agent
CONF_DIR=/etc/amco
KUBECONFIG_PATH=$CONF_DIR/kubeconfig
STATE_DIR=/var/lib/amco
LOG=/var/log/aix-service-proxy.log
SUBSYS=aix-service-proxy
GROUP=kubernetes

binary=""
kubeconfig=""
cert=/var/lib/kubelet/pki/kubelet-client-current.pem
uninstall=0
while getopts "b:k:c:u" opt; do
	case $opt in
	b) binary=$OPTARG ;;
	k) kubeconfig=$OPTARG ;;
	c) cert=$OPTARG ;;
	u) uninstall=1 ;;
	*) sed -n '3,22p' "$0"; exit 2 ;;
	esac
done
shift $((OPTIND - 1))
[ "${1:-}" = "--" ] && shift
extra="$*"

if [ "$(uname -s)" != "AIX" ]; then
	echo "this script must run on the AIX node" >&2
	exit 1
fi

if [ $uninstall -eq 1 ]; then
	stopsrc -s $SUBSYS >/dev/null 2>&1 || true
	rmitab $SUBSYS >/dev/null 2>&1 || true
	rmssys -s $SUBSYS >/dev/null 2>&1 || true
	# The proxy leaves its lo0 aliases in place when it stops (so a restart
	# does not disturb clients); remove them now.
	[ -x $BIN ] && $BIN proxy --cleanup --state-file=$STATE_DIR/service-proxy-aliases.json || true
	echo "removed SRC subsystem $SUBSYS, its inittab entry and its lo0 aliases"
	exit 0
fi

mkdir -p $BIN_DIR $CONF_DIR $STATE_DIR
chmod 0700 $CONF_DIR $STATE_DIR
if [ -n "$binary" ]; then
	cp "$binary" $BIN.new
	chmod 0755 $BIN.new
	mv $BIN.new $BIN
fi
if [ -n "$kubeconfig" ]; then
	cp "$kubeconfig" $KUBECONFIG_PATH
	chmod 0600 $KUBECONFIG_PATH
fi
[ -x $BIN ] || { echo "$BIN is missing; pass -b or run install-agent.sh first" >&2; exit 2; }
[ -f $KUBECONFIG_PATH ] || { echo "$KUBECONFIG_PATH is missing; pass -k or run install-agent.sh first" >&2; exit 2; }
[ -f "$cert" ] || echo "warning: client certificate $cert does not exist yet; the proxy retries until it does" >&2

args="proxy --kubeconfig=$KUBECONFIG_PATH --client-cert=$cert --state-file=$STATE_DIR/service-proxy-aliases.json --v=2"
[ -n "$extra" ] && args="$args $extra"

# (Re)define the subsystem:
#   -u 0            root: it adds lo0 aliases and binds ports below 1024 (DNS)
#   -S -n 15 -f 9   signal communication: SIGTERM to stop, SIGKILL to force
#   -w 15           connections are cut on stop anyway; do not wait long
#   -R              restart the proxy if it exits abnormally
#   -Q              single instance
lssrc -s $SUBSYS >/dev/null 2>&1 && { stopsrc -s $SUBSYS >/dev/null 2>&1 || true; rmssys -s $SUBSYS; }
mkssys -s $SUBSYS -G $GROUP -p $BIN -a "$args" -u 0 \
	-S -n 15 -f 9 -w 15 -R -Q \
	-i /dev/null -o $LOG -e $LOG

# Start at boot once TCP/IP is up (the proxy needs the API server).
entry="$SUBSYS:2:once:/usr/bin/startsrc -s $SUBSYS >/dev/console 2>&1"
if lsitab $SUBSYS >/dev/null 2>&1; then
	chitab "$entry"
else
	mkitab -i rctcpip "$entry"
fi

startsrc -s $SUBSYS
lssrc -s $SUBSYS
echo "aix-service-proxy installed; logs: $LOG"

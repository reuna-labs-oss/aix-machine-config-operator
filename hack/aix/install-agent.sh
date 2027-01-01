#!/usr/bin/sh
#
# Installs the AMCO node agent on an AIX node as the "amco-agent" SRC
# subsystem (group "kubernetes", alongside containerd and the kubelet) and
# starts it at boot from /etc/inittab. Run as root on the AIX node.
#
#   install-agent.sh -b ./amco-agent -k ./kubeconfig [-n NODE_NAME] [-- EXTRA_AGENT_ARGS]
#   install-agent.sh -u
#
#   -b  amco-agent binary built with `make agent-aix`
#   -k  kubeconfig for the amco-agent service account
#       (create it with hack/agent-kubeconfig.sh)
#   -n  Kubernetes node name (default: the hostname in lower case, as the
#       kubelet registers it; pass the kubelet's --hostname-override if set)
#   -u  uninstall: stop and remove the subsystem, and delete the credentials
#       that it used and wrote (its kubeconfig and the cluster's pull secret).
#       Other files are left in place.
#
# Everything after "--" is appended to the agent arguments, e.g. "-- --v=4".
set -eu

BIN_DIR=/opt/amco/bin
BIN=$BIN_DIR/amco-agent
CONF_DIR=/etc/amco
KUBECONFIG_PATH=$CONF_DIR/kubeconfig
LOG=/var/log/amco-agent.log
SUBSYS=amco-agent
GROUP=kubernetes
# Seconds to stop in before it is killed.
STOP_TIMEOUT=300

binary=""
kubeconfig=""
node=$(hostname | tr '[:upper:]' '[:lower:]')
uninstall=0
while getopts "b:k:n:u" opt; do
	case $opt in
	b) binary=$OPTARG ;;
	k) kubeconfig=$OPTARG ;;
	n) node=$OPTARG ;;
	u) uninstall=1 ;;
	*) sed -n '3,19p' "$0"; exit 2 ;;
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
	rm -f $KUBECONFIG_PATH /var/lib/kubelet/config.json
	echo "removed SRC subsystem $SUBSYS, its inittab entry and credentials ($BIN and other files left in place)"
	exit 0
fi

[ -n "$binary" ] && [ -n "$kubeconfig" ] || { echo "-b and -k are required" >&2; exit 2; }

mkdir -p $BIN_DIR $CONF_DIR
chmod 0700 $CONF_DIR
cp "$binary" $BIN.new
chmod 0755 $BIN.new
mv $BIN.new $BIN
cp "$kubeconfig" $KUBECONFIG_PATH
chmod 0600 $KUBECONFIG_PATH

args="run --node-name=$node --kubeconfig=$KUBECONFIG_PATH --v=2"
[ -n "$extra" ] && args="$args $extra"

# (Re)define the subsystem:
#   -S -n 15 -f 9   signal communication: SIGTERM to stop, SIGKILL to force
#   -w              give an apply in progress 5 minutes before SIGKILL
#   -R              restart the agent if it exits abnormally
#   -Q              single instance
remove_subsystem
mkssys -s $SUBSYS -G $GROUP -p $BIN -a "$args" -u 0 \
	-S -n 15 -f 9 -w $STOP_TIMEOUT -R -Q \
	-i /dev/null -o $LOG -e $LOG

# Start at boot once TCP/IP is up (the agent needs the API server).
entry="$SUBSYS:2:once:/usr/bin/startsrc -s $SUBSYS >/dev/console 2>&1"
if lsitab $SUBSYS >/dev/null 2>&1; then
	chitab "$entry"
else
	mkitab -i rctcpip "$entry"
fi

start_subsystem
echo "amco-agent installed; logs: $LOG"

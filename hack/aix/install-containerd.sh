#!/usr/bin/sh
#
# Registers containerd-aix as the SRC subsystem "containerd" (group
# "kubernetes", alongside the kubelet and amco-agent) and starts it at boot
# from /etc/inittab. amco-agent restarts containerd under that name and
# reports the node Degraded if it is not registered. Run as root on the AIX
# node, before install-kubelet.sh.
#
#   install-containerd.sh -d DIR [-- EXTRA_CONTAINERD_ARGS]
#   install-containerd.sh -u
#
#   -d  directory with the containerd-aix binaries: containerd,
#       containerd-shim-wpar-v1 and, if wanted, ctr
#   -u  uninstall (stops and removes the subsystem; files are left in place)
#
# A missing /etc/containerd/config.toml is created. An existing one is kept,
# but it must import /etc/containerd/conf.d/*.toml, where AMCO puts its files.
set -eu

BIN_DIR=/opt/containerd/bin
BIN=$BIN_DIR/containerd
CONF_DIR=/etc/containerd
CONF=$CONF_DIR/config.toml
LOG=/var/log/containerd.log
SUBSYS=containerd
GROUP=kubernetes
# Seconds to stop in before it is killed.
STOP_TIMEOUT=60

dir=""
uninstall=0
while getopts "d:u" opt; do
	case $opt in
	d) dir=$OPTARG ;;
	u) uninstall=1 ;;
	*) sed -n '3,17p' "$0"; exit 2 ;;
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
	echo "removed SRC subsystem $SUBSYS and its inittab entry ($BIN_DIR and $CONF_DIR left in place)"
	exit 0
fi

[ -n "$dir" ] || { echo "-d is required" >&2; exit 2; }
for f in containerd containerd-shim-wpar-v1; do
	[ -f "$dir/$f" ] || { echo "$dir/$f is missing" >&2; exit 1; }
done
if [ -f $CONF ] && ! grep '^imports' $CONF | grep -F "$CONF_DIR/conf.d/*.toml" >/dev/null; then
	echo "$CONF must contain: imports = [\"$CONF_DIR/conf.d/*.toml\"]" >&2
	exit 1
fi

mkdir -p $BIN_DIR $CONF_DIR/conf.d
for f in containerd containerd-shim-wpar-v1 ctr; do
	[ -f "$dir/$f" ] || continue
	cp "$dir/$f" $BIN_DIR/$f.new
	chmod 0755 $BIN_DIR/$f.new
	mv $BIN_DIR/$f.new $BIN_DIR/$f
done
[ -f $CONF ] || cat >$CONF <<EOF
version = 3
imports = ["$CONF_DIR/conf.d/*.toml"]
EOF

args="--config=$CONF"
[ -n "$extra" ] && args="$args $extra"

#   -S -n 15 -f 9   SIGTERM to stop, SIGKILL to force; containers keep running
#   -w              a minute to shut down before SIGKILL
#   -R              restart on abnormal exit
#   -Q              single instance
remove_subsystem
mkssys -s $SUBSYS -G $GROUP -p $BIN -a "$args" -u 0 \
	-S -n 15 -f 9 -w $STOP_TIMEOUT -R -Q \
	-i /dev/null -o $LOG -e $LOG

# Start at boot; install-kubelet.sh puts the kubelet's entry after this one.
entry="$SUBSYS:2:once:/usr/bin/startsrc -s $SUBSYS >/dev/console 2>&1"
if lsitab $SUBSYS >/dev/null 2>&1; then
	chitab "$entry"
else
	mkitab -i rctcpip "$entry"
fi

start_subsystem
echo "containerd registered as SRC subsystem $SUBSYS; log: $LOG"

#!/usr/bin/env bash
# Freezes one running lease of a kind for a duration, thaws it, and
# prints whether its session resumed (goal
# memory-pressure-freezes-the-lowest-priority-job): the check an
# operator runs before naming a kind under node.yaml's
# v1.pressure.freezable, since a kind that cannot survive a pause of its
# own processes must stay off that list (internal/nodev1/freeze.go).
#
# It finds the oldest lease of <kind> in the v1 node's status
# (~/.mesh/node-v1/node.status), its pod's container through podman's
# mesh.v1.lease label, and that container's cgroup v2 directory through
# /proc/<pid>/cgroup, the same way PodmanMeter resolves it. It writes 1
# to the cgroup's cgroup.freeze, waits <duration>, writes 0, waits
# RESUME_WAIT, and reads cpu.stat's usage_usec at each step: the session
# resumed when it used CPU after the thaw. A cgroup left frozen by an
# interrupted run is thawed on exit, whatever ended it.
#
# Prints:
#   lease <id> (<kind>) cgroup <dir>
#   frozen <duration>: usage_usec <before> -> <while frozen>
#   thawed: usage_usec <after thaw>
#   resumed: yes|no
# Exits 0 once it has frozen and thawed a lease, whatever it read;
# 1 when no lease of <kind> runs or its cgroup cannot be found.
#
# usage: scripts/freeze-survival.sh <kind> <duration>
#   duration is sleep(1)'s, e.g. 30s or 0.5
#   MESH_STATUS  the v1 node's status file (~/.mesh/node-v1/node.status)
#   PODMAN       the podman to ask (podman)
#   PROC         /proc
#   CGROUP_ROOT  /sys/fs/cgroup
#   RESUME_WAIT  how long after the thaw to wait for CPU use (5s)
set -uo pipefail

if [ $# -ne 2 ]; then
  echo "usage: $0 <kind> <duration>" >&2
  exit 2
fi
kind="$1"
duration="$2"
status="${MESH_STATUS:-$HOME/.mesh/node-v1/node.status}"
podman="${PODMAN:-podman}"
proc="${PROC:-/proc}"
root="${CGROUP_ROOT:-/sys/fs/cgroup}"
resume_wait="${RESUME_WAIT:-5s}"

[ -r "$status" ] || { echo "no v1 node status at $status" >&2; exit 1; }
lease=$(jq -r --arg k "$kind" '[.leases[]? | select(.kind == $k or (.kind | split("/") | last) == $k)] | sort_by(.since) | first | .lease_id // empty' "$status")
[ -n "$lease" ] || { echo "no running lease of kind $kind" >&2; exit 1; }

pid=$($podman ps --filter "label=mesh.v1.lease=$lease" --format '{{.Pid}}' | awk '$1 > 0 { print; exit }')
[ -n "$pid" ] || { echo "lease $lease: no running container" >&2; exit 1; }
cg=$(sed -n 's/^0:://p' "$proc/$pid/cgroup" 2>/dev/null)
dir="$root$cg"
if [ -z "$cg" ] || [ "$cg" = / ] || [ ! -e "$dir/cgroup.freeze" ]; then
  echo "lease $lease: no cgroup v2 freezer for pid $pid" >&2
  exit 1
fi

usage() { awk '$1 == "usage_usec" { print $2 }' "$dir/cpu.stat" 2>/dev/null; }

thaw() { echo 0 > "$dir/cgroup.freeze"; }
trap thaw EXIT

echo "lease $lease ($kind) cgroup $dir"
before=$(usage)
echo 1 > "$dir/cgroup.freeze"
sleep "$duration"
held=$(usage)
echo "frozen $duration: usage_usec $before -> $held"
thaw
sleep "$resume_wait"
after=$(usage)
echo "thawed: usage_usec $after"
if [ -n "$after" ] && [ -n "$held" ] && [ "$after" -gt "$held" ]; then
  echo "resumed: yes"
else
  echo "resumed: no"
fi
exit 0

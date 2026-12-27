#!/usr/bin/env bash
# Disposable GitHub-hosted Ubuntu VM only. All network services live in a
# fresh network namespace containing only loopback.
set -euo pipefail
if [[ ${GITHUB_ACTIONS:-} != true || ${IR_RUNNER_KIND:-} != github-hosted ||
      ${RUNNER_OS:-} != Linux || ${GITHUB_REPOSITORY:-} != integrated-recorder/storage.nfs ||
      $(uname -s) != Linux || $(uname -m) != x86_64 ||
      ! -r /etc/os-release ]] || ! grep -qx 'VERSION_ID="24.04"' /etc/os-release; then
  echo 'Requires the disposable Ubuntu 24.04 x86_64 hosted workflow' >&2
  exit 1
fi
if [[ $# != 3 || $1 != /* || $2 != /* || $3 != /* || ! -x $1 || ! -x $2 || ! -f $3/go.mod ]]; then
  echo 'Usage: ci-nfsv3.sh /absolute/provider /absolute/conformance /absolute/pinned-core' >&2
  exit 1
fi
binary=$1
conformance=$2
core=$3
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
if [[ -e /etc/nfs.conf.d/ir-local.conf ]] ||
   grep -qs '^[^#[:space:]]' /etc/exports /etc/exports.d/*.exports 2>/dev/null ||
   mountpoint -q /proc/fs/nfsd ||
   systemctl is-active --quiet nfs-server ||
   systemctl is-active --quiet rpcbind ||
   [[ -e /run/rpcbind.sock || -e /run/rpcbind/rpcbind.sock ]]; then
  echo 'Refusing to change an existing NFS or RPC service' >&2
  exit 1
fi
sudo -n true
root=$(mktemp -d /tmp/ir-nfsv3.XXXXXXXX)
chmod 755 "$root"
ns="ir-nfs-$(basename "$root" | tr '.' '-')"
stage=
policy_created=0
namespace_created=0
nfsd_mounted=0
nfs_started=0
exported=0
mount_created=0
rpcbind_pid=
mountd_pid=
cleanup() {
  local status=$?
  trap - EXIT
  set +e
  if [[ $status != 0 ]]; then
    for log in "$root/rpcbind.log" "$root/mountd.log"; do
      if [[ -r $log ]]; then tail -n 8 "$log"; fi
    done
  fi
  if [[ $mount_created == 1 ]] && mountpoint -q "$root/client"; then
    if ! sudo umount "$root/client"; then
      echo "Could not unmount disposable NFS client; preserving $root" >&2
      status=1
    fi
  fi
  if [[ $exported == 1 ]]; then sudo nsenter --net="/run/netns/$ns" exportfs -u "127.0.0.1:$root/export"; fi
  if [[ $nfs_started == 1 ]]; then sudo nsenter --net="/run/netns/$ns" rpc.nfsd 0; fi
  for pid in "$mountd_pid" "$rpcbind_pid"; do
    if [[ -n $pid ]]; then sudo kill "$pid" 2>/dev/null; wait "$pid" 2>/dev/null; fi
  done
  if [[ $nfsd_mounted == 1 ]]; then sudo umount /proc/fs/nfsd; fi
  if [[ $namespace_created == 1 ]]; then sudo ip netns delete "$ns"; fi
  if [[ $policy_created == 1 ]]; then sudo rm -f /usr/sbin/policy-rc.d; fi
  if [[ -n $stage ]]; then rm -rf -- "$stage"; fi
  if ! mountpoint -q "$root/client"; then
    sudo rm -rf -- "$root"
  else
    status=1
  fi
  exit "$status"
}
trap cleanup EXIT
# Prevent package installation from starting host RPC/NFS services.
if [[ -e /usr/sbin/policy-rc.d ]]; then
  echo 'Refusing to replace existing service policy' >&2
  exit 1
fi
printf '#!/bin/sh\nexit 101\n' | sudo tee /usr/sbin/policy-rc.d >/dev/null
policy_created=1
sudo chmod 755 /usr/sbin/policy-rc.d
sudo apt-get update -qq
sudo apt-get install -y --no-install-recommends nfs-kernel-server nfs-common rpcbind iproute2 util-linux
sudo rm /usr/sbin/policy-rc.d
policy_created=0
if systemctl is-active --quiet nfs-server || systemctl is-active --quiet rpcbind; then
  echo 'Unexpected host NFS or RPC service' >&2
  exit 1
fi
if [[ -n $(sudo exportfs -s) ]]; then
  echo 'Refusing to modify existing kernel export records' >&2
  exit 1
fi
if ! modinfo nfsd >/dev/null 2>&1; then
  sudo apt-get install -y --no-install-recommends "linux-modules-extra-$(uname -r)"
fi
sudo modprobe nfsd
sudo modprobe nfs
sudo ip netns add "$ns"
namespace_created=1
sudo ip -n "$ns" link set lo up
# Reproduce Docker's low-port policy inside this disposable namespace only.
sudo nsenter --net="/run/netns/$ns" sysctl -q -w net.ipv4.ip_unprivileged_port_start=0
# nfsd's control filesystem is created while in the new network namespace.
sudo nsenter --net="/run/netns/$ns" mount -t nfsd nfsd /proc/fs/nfsd
nfsd_mounted=1
sudo install -d -m 0755 "$root/export" "$root/client"
sudo chown 10001:10001 "$root/export"
sudo nsenter --net="/run/netns/$ns" rpcbind -f >"$root/rpcbind.log" 2>&1 &
rpcbind_pid=$!
for _ in {1..50}; do
  if sudo nsenter --net="/run/netns/$ns" rpcinfo -T tcp 127.0.0.1 100000 2 >/dev/null 2>&1; then break; fi
  sleep 0.1
done
sudo nsenter --net="/run/netns/$ns" rpcinfo -T tcp 127.0.0.1 100000 2 >/dev/null
sudo nsenter --net="/run/netns/$ns" rpc.nfsd -H 127.0.0.1 -U -N 4 -V 3 4
nfs_started=1
sudo nsenter --net="/run/netns/$ns" rpc.mountd -F -p 20048 >"$root/mountd.log" 2>&1 &
mountd_pid=$!
for _ in {1..50}; do
  if sudo nsenter --net="/run/netns/$ns" rpcinfo -T tcp 127.0.0.1 100005 3 >/dev/null 2>&1; then break; fi
  sleep 0.1
done
sudo nsenter --net="/run/netns/$ns" rpcinfo -T tcp 127.0.0.1 100005 3 >/dev/null
sudo nsenter --net="/run/netns/$ns" rpcinfo -T tcp 127.0.0.1 100003 3 >/dev/null
sudo nsenter --net="/run/netns/$ns" exportfs -i -o rw,sync,root_squash,no_subtree_check,sec=sys "127.0.0.1:$root/export"
exported=1
sudo nsenter --net="/run/netns/$ns" mount -t nfs -o vers=3,proto=tcp,mountproto=tcp,sec=sys,nolock,hard,actimeo=0,lookupcache=none,nosuid,nodev,noexec \
  "127.0.0.1:$root/export" "$root/client"
mount_created=1
findmnt -n -o FSTYPE,SOURCE,OPTIONS --mountpoint "$root/client"
# Build and run all project code as an unprivileged user.
stage=$(mktemp -d "$core/irnfsfixtureXXXXXXXX")
sed '1,2d' "$script_dir/verify-legacy.go" > "$stage/main.go"
(cd "$core" && CGO_ENABLED=0 go build -trimpath -o "$root/fixture" "./$(basename "$stage")")
install -m 0755 "$binary" "$root/provider"
install -m 0755 "$conformance" "$root/conformance"
python3 - "$root/config.json" "$root/export" <<'PY'
import json, sys
with open(sys.argv[1], "w", encoding="utf-8") as f:
    json.dump({"values": {"server": "127.0.0.1", "export": sys.argv[2]}}, f)
PY
chmod 600 "$root/config.json"
sudo chown 10001:10001 "$root/config.json"
sudo nsenter --net="/run/netns/$ns" setpriv --reuid=10001 --regid=10001 --clear-groups \
  "$root/conformance" --binary "$root/provider" --config "$root/config.json" --json
sudo nsenter --net="/run/netns/$ns" setpriv --reuid=10001 --regid=10001 --clear-groups \
  "$root/fixture" "$root/provider" "$root/export" "$root/client"

sudo nsenter --net="/run/netns/$ns" setpriv --reuid=10001 --regid=10001 --clear-groups \
  sh -c '"$1/provider" --capacity < "$1/config.json"' sh "$root" | \
  python3 -c 'import json,sys; c=json.load(sys.stdin); assert c["blocks"]>0 and c["block_size"]==1 and 0<=c["available"]<=c["free"]<=c["blocks"]; print("NFSv3 FSSTAT verified")'

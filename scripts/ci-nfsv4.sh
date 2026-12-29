#!/usr/bin/env bash
# Disposable GitHub-hosted Ubuntu VM only. All daemons, mounts and configuration
# run in private network and mount namespaces. Never run on a deployed host.
set +x
set -euo pipefail
umask 077

if [[ ${1:-} != --inside ]]; then
  if [[ ${GITHUB_ACTIONS:-} != true || ${IR_RUNNER_KIND:-} != github-hosted ||
        ${RUNNER_OS:-} != Linux ||
        ( ${GITHUB_REPOSITORY:-} != integrated-recorder/storage.nfs && ${GITHUB_REPOSITORY:-} != integrated-recorder/core ) ||
        $(uname -s) != Linux || $(uname -m) != x86_64 ||
        ! -r /etc/os-release ]] || ! grep -qx 'VERSION_ID="24.04"' /etc/os-release; then
    echo 'Requires the disposable Ubuntu 24.04 x86_64 hosted workflow' >&2
    exit 1
  fi
  if [[ $# -lt 1 || $1 != /* || ! -x $1 ]]; then
    echo 'Usage: ci-nfsv4.sh /absolute/test-command [arguments...]' >&2
    exit 1
  fi
  if [[ -e /etc/nfs.conf.d/ir-local.conf ]] ||
     grep -qs '^[^#[:space:]]' /etc/exports /etc/exports.d/*.exports 2>/dev/null ||
     mountpoint -q /proc/fs/nfsd ||
     systemctl is-active --quiet nfs-server ||
     systemctl is-active --quiet rpcbind ||
     [[ -e /run/rpcbind.sock || -e /run/rpcbind/rpcbind.sock || -e /usr/sbin/policy-rc.d ]]; then
    echo 'Refusing to modify an existing NFS/RPC service or service policy' >&2
    exit 1
  fi
  sudo -n true
  # Prevent package maintainer scripts from starting host services.
  policy_created=0
  root=
  cleanup_outer() {
    local status=$?
    trap - EXIT
    set +e
    if [[ $policy_created == 1 ]]; then sudo rm -f /usr/sbin/policy-rc.d || status=1; fi
    if [[ -n $root ]]; then sudo rm -rf -- "$root" || status=1; fi
    exit "$status"
  }
  trap cleanup_outer EXIT
  printf '#!/bin/sh\nexit 101\n' | sudo tee /usr/sbin/policy-rc.d >/dev/null
  policy_created=1
  sudo chmod 755 /usr/sbin/policy-rc.d
  sudo apt-get update -qq
  sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    nfs-kernel-server nfs-common rpcbind iproute2 util-linux krb5-kdc krb5-admin-server \
    krb5-user python3 openssl
  sudo rm -f /usr/sbin/policy-rc.d
  policy_created=0
  if systemctl is-active --quiet nfs-server || systemctl is-active --quiet rpcbind ||
     systemctl is-active --quiet krb5-kdc; then
    echo 'Unexpected host NFS, RPC or KDC service' >&2
    exit 1
  fi
  if ! modinfo nfsd >/dev/null 2>&1; then
    sudo apt-get install -y --no-install-recommends "linux-modules-extra-$(uname -r)"
  fi
  sudo modprobe nfsd
  sudo modprobe nfs
  sudo modprobe sunrpc
  sudo modprobe auth_rpcgss
  root=$(mktemp -d /tmp/ir-nfsv4.XXXXXXXX)
  chmod 755 "$root"
  # A mount namespace also isolates /etc, /run, rpc_pipefs and exportfs state.
  sudo -n unshare --mount --net --propagation private --fork \
    bash "$(realpath "${BASH_SOURCE[0]}")" --inside "$root" "$@"
  exit
fi

# Only the outer invocation may enter here. The namespace must have only lo.
root=${2:?}
shift 2
[[ $EUID == 0 && $root == /tmp/ir-nfsv4.* && -d $root ]] || exit 1
[[ $(ip -o link show | wc -l) -eq 1 && $(ip -o link show | cut -d: -f2 | xargs) == lo ]] || {
  echo 'Refusing to run outside a fresh network namespace' >&2
  exit 1
}
test_command=$1
shift
pids=()
mounted_client=0
nfs_started=0
cleanup_inner() {
  local status=$?
  trap - EXIT
  set +e
  if [[ $status != 0 ]]; then
    # Daemon logs can contain authentication metadata. Never print secret files.
    for name in kdc rpcbind mountd svcgssd gssd idmapd nfsdcld; do
      if [[ -s $root/$name.log ]]; then
        echo "$name daemon log (last 8 lines)" >&2
        tail -n 8 "$root/$name.log" >&2
      fi
    done
  fi
  if [[ $mounted_client == 1 ]]; then umount "$root/client" || status=1; fi
  if [[ $nfs_started == 1 ]]; then rpc.nfsd 0 || status=1; fi
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null; done
  for pid in "${pids[@]}"; do wait "$pid" 2>/dev/null; done
  # Private mounts disappear when the namespace exits.
  exit "$status"
}
trap cleanup_inner EXIT
trap 'echo "NFS lab setup stopped at line $LINENO" >&2' ERR
ip link set lo up
# There is no non-loopback interface or route in this namespace.
sysctl -q -w net.ipv4.ip_unprivileged_port_start=0
mkdir -m 700 "$root/etc-upper" "$root/etc-work" "$root/private"
# Overlay protects the runner's actual system configuration and credentials.
mount -t overlay overlay -o "lowerdir=/etc,upperdir=$root/etc-upper,workdir=$root/etc-work" /etc
# The overlay root inherits the upper directory mode. Unprivileged rpcbind
# and the test client must be able to resolve the lab names in private /etc.
chmod 0755 /etc
mount -t tmpfs -o mode=755,nosuid,nodev tmpfs /run
mount -t tmpfs -o mode=755,nosuid,nodev tmpfs /var/lib/nfs
install -d -m 0755 /var/lib/nfs/{rpc_pipefs,v4recovery} /run/rpc_pipefs /run/rpcbind /run/krb5kdc
mount -t rpc_pipefs rpc_pipefs /var/lib/nfs/rpc_pipefs
mount --bind /var/lib/nfs/rpc_pipefs /run/rpc_pipefs
touch /var/lib/nfs/{etab,rmtab}
mount -t nfsd nfsd /proc/fs/nfsd

cat > /etc/hosts <<'HOSTS'
127.0.0.1 localhost nfs.lab.invalid kdc.lab.invalid
::1 localhost
HOSTS
chmod 0644 /etc/hosts
if getent passwd irclient >/dev/null || getent passwd 10001 >/dev/null ||
   getent group irclient >/dev/null || getent group 10001 >/dev/null; then
  echo 'UID or name reserved for the disposable Kerberos user is already in use' >&2
  exit 1
fi
printf 'irclient:x:10001:10001:Disposable NFS test:/nonexistent:/usr/sbin/nologin\n' >> /etc/passwd
printf 'irclient:x:10001:\n' >> /etc/group
cat > /etc/idmapd.conf <<'IDMAP'
[General]
Domain = lab.invalid
Local-Realms = IR.TEST
[Translation]
Method = nsswitch
GSS-Methods = static,nsswitch
[Static]
irclient@IR.TEST = irclient
[Mapping]
Nobody-User = nobody
Nobody-Group = nogroup
IDMAP
cat > /etc/krb5.conf <<'KRB'
[libdefaults]
 default_realm = IR.TEST
 dns_lookup_kdc = false
 dns_lookup_realm = false
 dns_canonicalize_hostname = false
 rdns = false
[realms]
 IR.TEST = {
  kdc = kdc.lab.invalid:88
 }
[domain_realm]
 .lab.invalid = IR.TEST
 lab.invalid = IR.TEST
KRB
chmod 644 /etc/krb5.conf /etc/idmapd.conf
cat > "$root/private/kdc.conf" <<KDC
[kdcdefaults]
 kdc_listen = 127.0.0.1:88
 kdc_tcp_listen = 127.0.0.1:88
[realms]
 IR.TEST = {
  database_name = $root/private/principal
  key_stash_file = $root/private/stash
  acl_file = $root/private/kadm5.acl
 }
KDC
export KRB5_KDC_PROFILE="$root/private/kdc.conf"
export KRB5_KTNAME="FILE:$root/private/server.keytab"
# Generate independent secrets without putting them in process arguments or logs.
python3 - "$root/private/master" "$root/password" <<'PY'
import os, secrets, sys
for path in sys.argv[1:]:
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w") as f:
        f.write(secrets.token_hex(32) + "\n")
PY
# setsid removes the controlling terminal so MIT tools read passwords from stdin.
{ cat "$root/private/master"; cat "$root/private/master"; } |
  setsid kdb5_util create -s -r IR.TEST >/dev/null 2>&1
# kadmin's command interpreter receives the password on stdin only.
{
  printf 'addprinc -pw '
  tr -d '\n' < "$root/password"
  printf ' irclient@IR.TEST\n'
  printf 'addprinc -randkey nfs/nfs.lab.invalid@IR.TEST\n'
  printf 'ktadd -k %s nfs/nfs.lab.invalid@IR.TEST\n' "$root/private/server.keytab"
  printf 'quit\n'
} | setsid kadmin.local >/dev/null 2>&1
[[ -s $root/private/server.keytab ]] || { echo 'Failed to create NFS keytab' >&2; exit 1; }
chmod 600 "$root/private/server.keytab"
krb5kdc -n -r IR.TEST -P "$root/private/kdc.pid" >"$root/kdc.log" 2>&1 &
pids+=("$!")
# Verify the password and KDC before exposing credentials to the test user.
for _ in {1..100}; do
  if setsid kinit -c "FILE:$root/private/check-cc" irclient@IR.TEST < "$root/password" >/dev/null 2>&1; then
    break
  fi
  sleep 0.1
done
[[ -s $root/private/check-cc ]] || { echo 'Kerberos password authentication failed' >&2; exit 1; }
kdestroy -c "FILE:$root/private/check-cc"
rm -f "$root/private/master"

echo "Checking private NFSv4 services after MIT KDC password login"
setpriv --reuid=10001 --regid=10001 --clear-groups getent hosts nfs.lab.invalid >/dev/null
rpcbind -f >"$root/rpcbind.log" 2>&1 &
pids+=("$!")
for _ in {1..50}; do
  if rpcinfo -T tcp 127.0.0.1 100000 2 >/dev/null 2>&1; then break; fi
  sleep 0.1
done
rpcinfo -T tcp 127.0.0.1 100000 2 >/dev/null
# Legacy server-side GSS daemon uses the private rpc_pipefs and keytab.
rpc.svcgssd -f -v -p nfs/nfs.lab.invalid@IR.TEST >"$root/svcgssd.log" 2>&1 &
pids+=("$!")
rpc.idmapd -f >"$root/idmapd.log" 2>&1 &
pids+=("$!")
# Handle v4 client tracking inside this mount namespace instead of allowing a
# kernel usermode helper to touch the host's stable storage.
install -d -m 0700 /var/lib/nfs/nfsdcld
nfsdcld -F -p /var/lib/nfs/rpc_pipefs -s /var/lib/nfs/nfsdcld >"$root/nfsdcld.log" 2>&1 &
pids+=("$!")
mkdir -m 755 "$root/pseudo" "$root/client"
mkdir -m 755 "$root/pseudo/export" "$root/pseudo/strict"
# Separate filesystems prevent walking from the permissive export into strict.
mount -t tmpfs -o size=32m,mode=0770,uid=10001,gid=10001,nosuid,nodev tmpfs "$root/pseudo/export"
mount -t tmpfs -o size=32m,mode=0770,uid=10001,gid=10001,nosuid,nodev tmpfs "$root/pseudo/strict"
if [[ -e /proc/fs/nfsd/nfsv4gracetime ]]; then
  echo 10 > /proc/fs/nfsd/nfsv4gracetime
fi
echo "Starting NFS service after namespace-local rpcbind"
rpc.nfsd -H 127.0.0.1 -U -V 3 -V 4 4
nfs_started=1
rpc.mountd -F -p 20048 >"$root/mountd.log" 2>&1 &
pids+=("$!")
for _ in {1..50}; do
  if rpcinfo -T tcp 127.0.0.1 100005 3 >/dev/null 2>&1; then break; fi
  sleep 0.1
done
rpcinfo -T tcp 127.0.0.1 100005 3 >/dev/null
echo "Checking NFSv4 by mounting the exported filesystem as a kernel client"
exportfs -i -o ro,fsid=0,sync,root_squash,no_subtree_check,sec=sys:krb5:krb5i:krb5p "127.0.0.1:$root/pseudo"
exportfs -i -o rw,fsid=1,sync,root_squash,no_subtree_check,sec=sys:krb5:krb5i:krb5p "127.0.0.1:$root/pseudo/export"
exportfs -i -o rw,fsid=2,sync,root_squash,no_subtree_check,sec=krb5p "127.0.0.1:$root/pseudo/strict"
# Kernel AUTH_SYS client is an independent reference. Allow the v4 grace period.
timeout 120 mount -t nfs -o vers=4.0,proto=tcp,sec=sys,hard,actimeo=0,lookupcache=none,nosuid,nodev,noexec \
  nfs.lab.invalid:/export "$root/client"
mounted_client=1
findmnt -n -o FSTYPE,SOURCE,OPTIONS --mountpoint "$root/client"
for pid in "${pids[@]}"; do
  if ! kill -0 "$pid" 2>/dev/null; then
    echo 'A required lab daemon exited during startup' >&2
    exit 1
  fi
done
# No user ticket remains. The test must acquire credentials using the password.
chown 10001:10001 "$root/password"
export IR_NFS_SERVER=nfs.lab.invalid IR_NFS_KDC=kdc.lab.invalid
export IR_NFS_EXPORT=/export IR_NFS_STRICT_EXPORT=/strict
export IR_NFS_PASSWORD_FILE="$root/password" IR_NFS_PRINCIPAL=irclient@IR.TEST
export IR_NFS_MOUNT="$root/client" IR_NFS_LAB_ROOT="$root" KRB5_CONFIG=/etc/krb5.conf
# Do not leak server credentials or KDC database paths into project code.
unset KRB5_KDC_PROFILE KRB5_KTNAME
install -d -m 0700 -o 10001 -g 10001 "$root/user"
export HOME="$root/user" KRB5CCNAME="FILE:$root/user/ccache"
cd "$HOME"
setpriv --reuid=10001 --regid=10001 --clear-groups "$test_command" "$@"

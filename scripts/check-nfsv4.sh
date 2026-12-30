#!/usr/bin/env bash
# This script runs as an unprivileged client inside ci-nfsv4.sh only.
set +x
set -euo pipefail
umask 077
[[ $(id -u) == 10001 && $(id -g) == 10001 && -s $IR_NFS_PASSWORD_FILE ]]
[[ $IR_NFS_LAB_ROOT == /tmp/ir-nfsv4.* && $IR_NFS_MOUNT == "$IR_NFS_LAB_ROOT/client" ]]
mountpoint -q "$IR_NFS_MOUNT"
[[ ! -e $HOME/ccache ]]
echo "Isolated KDC and kernel NFSv4.0 mount ready for UID 10001"
test -w "$IR_NFS_MOUNT"
cd "$HOME"
# Run the unchanged legacy client before the v4 connection load. The
# current v3 client must also handle a deliberately occupied port range.
"$1/fixture" "$1/provider" "$IR_NFS_LAB_ROOT/pseudo/export" "$IR_NFS_MOUNT" "$1/legacy"
python3 "$1/check.py" "$1"
"$1/rpc.test" -test.run '^TestReservedPortUnderContention$' -test.v

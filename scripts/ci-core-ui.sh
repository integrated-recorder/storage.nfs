#!/usr/bin/env bash
# Disposable GitHub-hosted Linux Core browser fixture. Prepare before isolation.
set +x
set -euo pipefail
umask 077
here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
fail() { echo "Invalid disposable Core UI fixture invocation at line ${BASH_LINENO[0]}" >&2; exit 1; }
case ${1:-} in
prepare)
  [[ ${GITHUB_ACTIONS:-} == true && ${IR_RUNNER_KIND:-} == github-hosted &&
     ${RUNNER_OS:-} == Linux &&
     ( ${GITHUB_REPOSITORY:-} == integrated-recorder/storage.nfs || ${GITHUB_REPOSITORY:-} == integrated-recorder/core ) ]] || fail
  [[ $# == 3 && $2 == /* && -f $2/go.mod && $3 == /* && -x $3 ]] || fail
  core=$2 binary=$3
  core_commit=$(git -C "$core" rev-parse HEAD)
  core_version=${IR_NFS_CORE_VERSION:-0.2.7}
  [[ $core_commit =~ ^[0-9a-f]{40}$ && $core_version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail
  stage=$(mktemp -d /tmp/ir-core-ui.XXXXXXXX)
  success=0
  cleanup() {
    if [[ $success != 1 ]]; then sudo rm -rf -- "$stage"; fi
  }
  trap cleanup EXIT
  chmod 755 "$stage"
  mkdir -p "$stage/core" "$stage/bin/initial" "$stage/scripts"
  # Build the UI in a copy so the pinned Core worktree remains untouched.
  (cd "$core" && tar --exclude=.git --exclude=node_modules --exclude='*.tsbuildinfo' -cf - .) |
    (cd "$stage/core" && tar -xf -)
  (cd "$stage/core" && npm --prefix web ci >&2 && npm --prefix web run build >&2)
  flags="-X github.com/integrated-recorder/core/internal/buildinfo.version=$core_version -X github.com/integrated-recorder/core/internal/buildinfo.commit=$core_commit -X github.com/integrated-recorder/core/internal/buildinfo.buildTime=2026-01-01T00:00:00Z -X github.com/integrated-recorder/core/internal/buildinfo.releaseChannel=stable"
  hostflags="$flags -X github.com/integrated-recorder/core/internal/runtimehost/bootstrap.defaultBundleDir=$stage/bin/initial -X github.com/integrated-recorder/core/internal/runtimehost/bootstrap.defaultBundledHLSBinary=$stage/bin/integrated-recorder-adapter-hls"
  (cd "$stage/core" && export CGO_ENABLED=0
   go build -trimpath -tags runtime_e2e -ldflags "$hostflags" -o "$stage/bin/runtime-host" ./cmd/runtime-host
   go build -trimpath -ldflags "$flags" -o "$stage/bin/initial/control-plane" ./cmd/control-plane
   go build -trimpath -ldflags "$flags" -o "$stage/bin/initial/recorder-engine" ./cmd/recorder-engine
   go build -trimpath -ldflags "$flags" -o "$stage/bin/integrated-recorder-adapter-hls" ./cmd/adapters/hls
   go build -trimpath -ldflags "$flags" -o "$stage/bin/storage-local" ./cmd/storage-local)
  command -v node > "$stage/bin/node-path"
  # Install the browser revision matching Core's Playwright before disconnecting.
  (cd "$stage/core/web" && PLAYWRIGHT_BROWSERS_PATH="$stage/bin/browsers" ./node_modules/.bin/playwright install chromium --only-shell >&2)
  install -m 755 "$binary" "$stage/bin/provider"
  install -m 755 "$here/ci-core-ui.sh" "$here/ci-core-ui.py" "$here/test-nfs-v4-ui.mjs" "$stage/scripts/"
  # A single self-signed loopback certificate is trusted only by the test host.
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=127.0.0.1' \
    -addext 'subjectAltName=IP:127.0.0.1' -keyout "$stage/registry.key" -out "$stage/registry.crt" >/dev/null 2>&1
  mkdir "$stage/state"
  chmod -R a+rX "$stage/core" "$stage/bin" "$stage/scripts"
  # The real Runtime Host rejects writable bundled binaries.
  chmod 0555 "$stage/bin/initial" "$stage/bin/initial/"* "$stage/bin/integrated-recorder-adapter-hls" "$stage/bin/storage-local"
  chmod 644 "$stage/registry.crt"
  chmod 600 "$stage/registry.key"
  chmod 700 "$stage/state"
  sudo chown 10001:10001 "$stage/registry.key" "$stage/state"
  success=1
  printf '%s\n' "$stage"
  ;;
run)
  [[ $# == 4 && $2 == /tmp/ir-core-ui.* && -d $2/state && $3 == /* && -x $3 && $4 == /* && -f $4/go.mod ]] || fail
  [[ $(id -u) == 10001 && $(id -g) == 10001 ]] || fail
  # Inherited sysfs may be tied to the parent network namespace.
  [[ $(ip -o link show | cut -d: -f2 | xargs) == lo ]] || fail
  exec python3 "$2/scripts/ci-core-ui.py" "$2"
  ;;
*) fail ;;
esac

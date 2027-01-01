#!/usr/bin/env bash
# The proxy of "proxy: observe" with the AWS provider against moto, in a network
# namespace with loopback alone: nothing in it can reach AWS, whatever a
# configuration says. Linux, with unshare, python3, and moto_server.
#
#   TFBRAID_TEST_ENGINE=tofu TF_CLI_CONFIG_FILE=mirror.tfrc e2e/observe.sh
#
# There is no way out to fetch from, so TF_CLI_CONFIG_FILE names a mirror that
# has the AWS provider, and the Go modules are in the cache (go mod download).
# MOTO is the command of the emulator, moto_server by default.
set -euo pipefail
cd "$(dirname "$0")/.."

if [ "${1-}" != inside ]; then
  : "${TFBRAID_TEST_ENGINE:?the engine to test with}"
  : "${TF_CLI_CONFIG_FILE:?a CLI configuration with a mirror that has the AWS provider}"
  exec unshare --map-root-user --net -- "$0" inside
fi

# Loopback is down in a new namespace.
python3 -I -c 'import fcntl, socket, struct; fcntl.ioctl(socket.socket(), 0x8914, struct.pack("16sH", b"lo", 0x49))'

"${MOTO:-moto_server}" -H 127.0.0.1 -p 5000 >/dev/null 2>&1 &
trap 'kill $!' EXIT
for _ in $(seq 100); do
  if (exec 3<>/dev/tcp/127.0.0.1/5000) 2>/dev/null; then break; fi
  sleep 0.1
done

GOPROXY=off TFBRAID_TEST_MOTO=http://127.0.0.1:5000 go test -count=1 -v -timeout 5m -run 'TestObserve|TestTheGuards' ./internal/tx

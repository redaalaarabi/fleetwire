#!/usr/bin/env bash
# Run the failure suite with the load generator on a second host, so that
# simulating the devices does not share CPUs with the stack.
#
#   STACK_ADDR=10.0.0.1 LOADGEN_SSH=ubuntu@10.0.0.2 scripts/two-host.sh
#
# Run it on the stack host. It builds the binaries, creates the dev PKI
# with STACK_ADDR among the certificate names, starts the Compose stack
# with the broker and API published on STACK_ADDR, copies the load
# generator and the CA bundle to the other host, and runs
# fleetwire-chaos there.
#
#   STACK_ADDR     required  address of this host as the load generator host
#                            reaches it (an IP or a name). It must be in the
#                            server certificates.
#   LOADGEN_SSH    required  [user@]host of the load generator host; key
#                            login without a prompt.
#   LOADGEN_ADDR             that host's own address, as this host and
#                            Prometheus reach it (default: the host part of
#                            LOADGEN_SSH). The load generator binds to it
#                            for /metrics and /status, plain HTTP: use a
#                            private network.
#   DEVICES        2000      devices per scenario
#   SCENARIOS      all       comma-separated, for example ingest-kill
#   REMOTE_DIR     /var/tmp/fleetwire-chaos
#                            devices' state on the load generator host
#                            (put it on tmpfs for large runs)
#   REMOTE_ROOT    /opt/fleetwire
#                            where the load generator and CA bundle go there
#
# Further arguments go to fleetwire-chaos run (for example -steady 2m).
#
# Needs on this host: docker with Compose v2, make, Go, openssl, ssh. On the
# other host: ssh, a POSIX shell, the same CPU architecture, and ports
# 18883, 8443 and 8444 of this host reachable, and its port 9466 reachable
# from this host.
set -euo pipefail
cd "$(dirname "$0")/.."

: "${STACK_ADDR:?set STACK_ADDR to the address of this host as the load generator host reaches it}"
: "${LOADGEN_SSH:?set LOADGEN_SSH to [user@]host of the load generator host}"
case $LOADGEN_SSH in -*) echo "LOADGEN_SSH must not start with '-'" >&2; exit 1 ;; esac
LOADGEN_ADDR=${LOADGEN_ADDR:-${LOADGEN_SSH#*@}}
DEVICES=${DEVICES:-2000}
REMOTE_DIR=${REMOTE_DIR:-/var/tmp/fleetwire-chaos}
REMOTE_ROOT=${REMOTE_ROOT:-/opt/fleetwire}
secrets=deploy/compose/secrets
cache=.cache/two-host

for tool in docker make openssl ssh; do
  command -v "$tool" >/dev/null || { echo "two-host.sh needs $tool" >&2; exit 1; }
done
rssh() { ssh -o BatchMode=yes -o ConnectTimeout=10 "$LOADGEN_SSH" "$@"; }

echo "== load generator host"
rssh true || { echo "cannot ssh to $LOADGEN_SSH without a prompt" >&2; exit 1; }
if [ "$(rssh uname -m)" != "$(uname -m)" ]; then
  echo "architectures differ ($(uname -m) here, $(rssh uname -m) there): build fleetwire-loadgen for the other one and copy it to $REMOTE_ROOT/bin yourself" >&2
  exit 1
fi

echo "== build"
make build

echo "== certificates for $STACK_ADDR"
make dev-ca DEV_CA_HOSTS="$STACK_ADDR"
# dev-ca never replaces an existing set, so a set made without STACK_ADDR is
# still there, and the devices would refuse the broker and the API. It is not
# regenerated here: that also replaces the CA and the keyring root key,
# which makes everything stored unreadable.
for cert in mosquitto api; do
  if ! openssl x509 -in "$secrets/$cert.pem" -noout -ext subjectAltName | grep -qiF "$STACK_ADDR"; then
    echo "$secrets/$cert.pem is not valid for $STACK_ADDR." >&2
    echo "Stop the stack, remove $secrets (this makes stored data unreadable: use a fresh stack) and run again." >&2
    exit 1
  fi
done

echo "== stack"
mkdir -p "$cache"
# The load generator's metrics are scraped from the other host.
sed "s|172.31.250.1:9466|$LOADGEN_ADDR:9466|" deploy/prometheus/prometheus.yml > "$cache/prometheus.yml"
grep -qF "$LOADGEN_ADDR:9466" "$cache/prometheus.yml" || { echo "deploy/prometheus/prometheus.yml has no load generator target to replace" >&2; exit 1; }
FW_BIND_ADDR=$STACK_ADDR FW_PROMETHEUS_CONFIG=$PWD/$cache/prometheus.yml \
  make up COMPOSE_OVERRIDE="-f deploy/compose/two-host.yaml"

echo "== copy the load generator to $LOADGEN_SSH"
rssh "mkdir -p '$REMOTE_ROOT/bin'"
rssh "cat > '$REMOTE_ROOT/bin/fleetwire-loadgen.new' && chmod 0755 '$REMOTE_ROOT/bin/fleetwire-loadgen.new' && mv '$REMOTE_ROOT/bin/fleetwire-loadgen.new' '$REMOTE_ROOT/bin/fleetwire-loadgen'" < bin/fleetwire-loadgen
rssh "cat > '$REMOTE_ROOT/ca-bundle.pem'" < "$secrets/ca-bundle.pem"

echo "== failure suite, $DEVICES devices"
scenario=()
[ -z "${SCENARIOS:-}" ] || scenario=(-scenario "$SCENARIOS")
exec bin/fleetwire-chaos run -devices "$DEVICES" "${scenario[@]}" \
  -loadgen-host "$LOADGEN_SSH" -loadgen-metrics "$LOADGEN_ADDR:9466" \
  -remote-bin "$REMOTE_ROOT/bin" -remote-ca "$REMOTE_ROOT/ca-bundle.pem" -remote-dir "$REMOTE_DIR" \
  -api "https://$STACK_ADDR:8443" -device-api "https://$STACK_ADDR:8444" -broker "tls://$STACK_ADDR:18883" \
  "$@"

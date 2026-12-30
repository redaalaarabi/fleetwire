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
#                            reaches it (an IPv4 address or a name). It must
#                            be in the server certificates.
#   STACK_BIND               IPv4 address of this host to publish on (default:
#                            STACK_ADDR, resolved if it is a name). Set it
#                            when STACK_ADDR is a NAT address that no
#                            interface here has.
#   LOADGEN_SSH    required  [user@]host of the load generator host; key
#                            login without a prompt.
#   LOADGEN_ADDR             that host's own address, as this host and
#                            Prometheus reach it (default: the host part of
#                            LOADGEN_SSH). The load generator binds to it
#                            for /metrics and /status, plain HTTP: use a
#                            private network.
#   DEVICES        2000      devices per scenario
#   SCENARIOS      all       comma-separated, for example ingest-kill
#   REMOTE_DIR     /var/tmp/fleetwire-chaos-<uid there>
#                            devices' state on the load generator host, a
#                            directory that the ssh user owns (put it on
#                            tmpfs for large runs)
#   REMOTE_ROOT    ~/.fleetwire
#                            where the load generator and CA bundle go there
#
# Further arguments go to fleetwire-chaos run (for example -steady 2m).
#
# Needs on this host: docker with Compose v2, make, Go, openssl, ssh. On the
# other host: ssh, a POSIX shell, the same CPU architecture, a clock within
# 500 ms of this one (NTP), ports 18883, 8443 and 8444 of this host
# reachable, and its port 9466 reachable from this host.
#
# The stack stays published on STACK_BIND after the run; `make down` or
# `make up` (which binds to 127.0.0.1 again) ends that.
set -euo pipefail
cd "$(dirname "$0")/.."

: "${STACK_ADDR:?set STACK_ADDR to the address of this host as the load generator host reaches it}"
: "${LOADGEN_SSH:?set LOADGEN_SSH to [user@]host of the load generator host}"
LOADGEN_ADDR=${LOADGEN_ADDR:-${LOADGEN_SSH#*@}}
DEVICES=${DEVICES:-2000}
secrets=deploy/compose/secrets
cache=.cache/two-host

die() { echo "two-host.sh: $*" >&2; exit 1; }
# These values reach make, sed, ssh and the remote shell, so they are held to
# the characters that addresses and paths need.
addr_re='^[A-Za-z0-9][A-Za-z0-9.-]*$'
path_re='^/[A-Za-z0-9/._-]*$'
[[ $STACK_ADDR =~ $addr_re ]] || die "STACK_ADDR must be an IPv4 address or a host name"
[[ $LOADGEN_ADDR =~ $addr_re ]] || die "LOADGEN_ADDR must be an IPv4 address or a host name (set it if LOADGEN_SSH names an ssh alias)"
[[ $LOADGEN_SSH =~ ^([A-Za-z0-9._][A-Za-z0-9._-]*@)?[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || die "LOADGEN_SSH must be [user@]host"
[[ $DEVICES =~ ^[1-9][0-9]*$ ]] || die "DEVICES must be a positive number"

ipv4_re='^([0-9]{1,3}\.){3}[0-9]{1,3}$'
if [ -z "${STACK_BIND:-}" ]; then
  if [[ $STACK_ADDR =~ $ipv4_re ]]; then
    STACK_BIND=$STACK_ADDR
  else
    # Compose publishes ports on addresses, not names.
    STACK_BIND=$(getent ahostsv4 "$STACK_ADDR" | awk 'NR == 1 { print $1 }') || true
    # A host's own name often resolves to 127.0.1.1 there.
    case $STACK_BIND in 127.*) die "$STACK_ADDR resolves to $STACK_BIND here: set STACK_BIND to the address of the interface" ;; esac
  fi
fi
[[ $STACK_BIND =~ $ipv4_re ]] || die "cannot resolve $STACK_ADDR: set STACK_BIND to an IPv4 address of this host"
[ "$STACK_BIND" != 0.0.0.0 ] || die "STACK_BIND must be one address: 0.0.0.0 collides with the loopback ports and publishes everywhere"

for tool in docker make openssl ssh getent; do
  command -v "$tool" >/dev/null || die "needs $tool"
done
rssh() { ssh -o BatchMode=yes -o ConnectTimeout=10 -o ControlMaster=no -- "$LOADGEN_SSH" "$@"; }

echo "== load generator host"
rssh true || die "cannot ssh to $LOADGEN_SSH without a prompt"
arch=$(rssh uname -m)
[ "$arch" = "$(uname -m)" ] || die "architectures differ ($(uname -m) here, $arch there): build fleetwire-loadgen for the other one and run fleetwire-chaos -loadgen-host yourself"
# A directory the ssh user can write, unlike /opt.
# shellcheck disable=SC2016  # $HOME is the remote one.
REMOTE_ROOT=${REMOTE_ROOT:-$(rssh 'printf %s "$HOME"')/.fleetwire}
REMOTE_DIR=${REMOTE_DIR:-/var/tmp/fleetwire-chaos-$(rssh id -u)}
[[ $REMOTE_ROOT =~ $path_re && $REMOTE_DIR =~ $path_re ]] || die "REMOTE_ROOT and REMOTE_DIR must be absolute paths of letters, digits, / . _ -"

echo "== build"
make build

echo "== certificates for $STACK_ADDR"
make dev-ca DEV_CA_HOSTS="$STACK_ADDR"
# dev-ca never replaces an existing set, so a set made without STACK_ADDR is
# still there, and the devices would refuse the broker and the API. It is not
# regenerated here: that also replaces the CA and the keyring root key,
# which makes everything stored unreadable.
check=-checkhost
[[ $STACK_ADDR =~ $ipv4_re ]] && check=-checkip
for cert in mosquitto api; do
  # openssl compares whole names; a text search would find 10.0.0.1 in a
  # certificate for 10.0.0.10. It reports the result only in its output.
  if ! openssl x509 -in "$secrets/$cert.pem" -noout "$check" "$STACK_ADDR" | grep -q 'does match'; then
    echo "$secrets/$cert.pem is not valid for $STACK_ADDR." >&2
    echo "Stop the stack, remove $secrets (this makes stored data unreadable: use a fresh stack) and run again." >&2
    exit 1
  fi
done

echo "== stack"
mkdir -p "$cache"
# The load generator's metrics are scraped from the other host.
sed "s|172.31.250.1:9466|$LOADGEN_ADDR:9466|" deploy/prometheus/prometheus.yml > "$cache/prometheus.yml"
grep -qF "$LOADGEN_ADDR:9466" "$cache/prometheus.yml" || die "deploy/prometheus/prometheus.yml has no load generator target to replace"
# Prometheus runs as another user in its container.
chmod 0644 "$cache/prometheus.yml"
FW_BIND_ADDR=$STACK_BIND FW_PROMETHEUS_CONFIG=$PWD/$cache/prometheus.yml \
  make up COMPOSE_OVERRIDE="-f deploy/compose/two-host.yaml"

echo "== copy the load generator to $LOADGEN_SSH"
rssh "mkdir -p '$REMOTE_ROOT/bin'"
rssh "cat > '$REMOTE_ROOT/bin/fleetwire-loadgen.new' && chmod 0755 '$REMOTE_ROOT/bin/fleetwire-loadgen.new' && mv '$REMOTE_ROOT/bin/fleetwire-loadgen.new' '$REMOTE_ROOT/bin/fleetwire-loadgen'" < bin/fleetwire-loadgen
rssh "cat > '$REMOTE_ROOT/ca-bundle.pem'" < "$secrets/ca-bundle.pem"

echo "== failure suite, $DEVICES devices"
scenario=()
[ -z "${SCENARIOS:-}" ] || scenario=(-scenario "$SCENARIOS")
echo "the broker and the API stay published on $STACK_BIND until make down or make up"
exec bin/fleetwire-chaos run -devices "$DEVICES" "${scenario[@]}" \
  -loadgen-host "$LOADGEN_SSH" -loadgen-metrics "$LOADGEN_ADDR:9466" \
  -remote-bin "$REMOTE_ROOT/bin" -remote-ca "$REMOTE_ROOT/ca-bundle.pem" -remote-dir "$REMOTE_DIR" \
  -api "https://$STACK_ADDR:8443" -device-api "https://$STACK_ADDR:8444" -broker "tls://$STACK_ADDR:18883" \
  "$@"

# Run the failure tests

The chaos runner checks the delivery guarantee under nine faults. A scenario
passes only with **0 missing and 0 duplicates**.

```console
$ make chaos                                           # all scenarios, 2,000 devices
$ make chaos SCENARIOS=network-cut,ingest-kill DEVICES=200
$ bin/fleetwire-chaos list
```

`make chaos` builds the binaries, starts the stack and runs
`bin/fleetwire-chaos run`; call the binary directly for the other flags
(`-steady`, `-after`, `-wal-sync`, `-interval`).

Each scenario: wait for a healthy stack, create a fresh tenant, start the
load generator and wait until it has started every device, keep steady load
(`-steady`, 60 s), inject the fault, hold it, recover, measure the recovery
time, keep load until `-after` (60 s) has passed since the fault ended,
stop the load generator (it drains and writes `results.jsonl`), and run the
checker. A device that does not start (at the beginning, or when agent-kill
restarts the load generator) fails the scenario, and so does a checker
report with fewer devices than the run asked for.

| Scenario | Fault | Recovery |
|---|---|---|
| `network-cut` | Toxiproxy disables the device-to-broker proxy for 60 s | enable |
| `network-degraded` | 300 ms ± 200 ms latency and 512 KB/s per connection, both ways; `reset_peer` on 5% of connections; 120 s | remove the toxics |
| `mosquitto-restart` | `docker compose restart mosquitto` | automatic |
| `kafka-broker-kill` | SIGKILL `kafka-2`, 60 s | start it |
| `kafka-outage` | stop all three brokers, 60 s | start them |
| `postgres-outage` | SIGKILL `postgres`, 60 s | start it |
| `bridge-kill` | SIGKILL `bridge-1`, 30 s | start it |
| `ingest-kill` | SIGKILL `ingest-1`, 30 s | start it |
| `agent-kill` | SIGKILL the whole load generator | restart it with the same state directory |

**Recovery time** is the time from the end of the fault until every device
is connected again and the p99 end-to-end delay of newly stored readings is
under 5 s, both holding for 30 s; it is measured to the start of those 30 s.
The p99 comes from Prometheus over a 20 s window that never reaches back
before the end of the fault, so readings stored while the stack was still
healthy cannot make a recovery look instant. Prometheus scrapes every 5 s,
so the runner cannot see a recovery faster than about 5 to 10 s. For
`agent-kill` the time includes reopening every device. It also includes the
devices' reconnect backoff (full jitter, up to 60 s), so it is often close
to a minute after long outages.

The tables recorded so far in `docs/results/` and the README were measured
with the earlier method. The runner queried the p99 over a 20 s window
every 2 s from the end of the fault and stopped at the first value under
5 s, without checking connections. That window could still hold mostly
readings committed before or during the fault, so the first query could
pass before a backlog reached the database. A recovery of `0s` in those
tables says that the first query passed, not that the backlog was already
stored.

The checker compares each device's line in `results.jsonl` (its last seq
and the gaps it reported) with what the database holds, and the table takes
its counts from the checker. **Devices** is the number of devices the
checker saw, so a device that never started shows as a short count and
fails the row. Besides missing and duplicate seqs, the checker counts
`beyond_last_seq`: stored seqs above the device's last seq, which is what a
device that lost its local state and reused seqs leaves behind. Any of them
fails the scenario. The row's note names failures that have no column of
their own.

Results go to `docs/results/<time>-<commit>.md` and `.json`. Raw logs,
`results.jsonl` and checker reports go to `docs/results/raw/` (git-ignored).
Each device's local log and keys are deleted once the checker has read
them; they are about nine files per device.

## Large runs on one machine

With thousands of devices, the load generator and the whole stack share one
machine, so the harness itself costs a large part of it. Two settings of
the host matter:

- Turn off Docker's userland proxy, which otherwise copies every byte of
  every device connection through a `docker-proxy` process (on the test VM
  it took about 15% of a core and 180 MB at 10,000 devices):

  ```console
  $ echo '{"userland-proxy": false}' | sudo tee /etc/docker/daemon.json
  $ sudo systemctl restart docker
  ```

- Leave memory for the devices: each load-generator device needs about
  150 KB, and Toxiproxy about the same per connection. A machine that swaps
  measures its disk, not fleetwire.
- Keep the devices' local state off the disk the database uses. Each
  device fsyncs its log and its state file, as a real device does on its
  own disk; on one machine thousands of them share one disk with
  PostgreSQL's commit flushes. At 10,000 devices on the earlier UpCloud
  test VM, ingest stored about 770 readings/s of the 1,000/s offered with
  the state on disk. With the state on tmpfs it stores every reading once,
  but a 4 vCPU host is still saturated: on the EC2 host (load average 100
  to 115) no scenario met the recovery rule within 10 minutes
  ([table](../results/2026-11-23T164507Z-8ffb129828b1.md)). The table
  records where the state was (the "Device state" line):

  ```console
  $ sudo mkdir -p /mnt/fw-devices && sudo mount -t tmpfs -o size=1g,mode=0700 tmpfs /mnt/fw-devices
  $ make chaos DEVICES=10000 STATE_DIR=/mnt/fw-devices
  ```

  10,000 devices need about 250 MB there; each scenario's state is deleted
  after its check.

## Large runs with the load generator on a second host

`scripts/two-host.sh` runs the suite with the stack on this host and the
load generator on another one, which removes the cost of simulating the
devices from the machine under test:

```console
$ STACK_ADDR=10.0.0.1 LOADGEN_SSH=ubuntu@10.0.0.2 DEVICES=10000 scripts/two-host.sh
```

Run it on the stack host. It builds the binaries, creates the dev PKI with
`STACK_ADDR` among the server certificate names, starts the stack with the
broker and the API listeners published on `STACK_ADDR`
(`deploy/compose/two-host.yaml`), points Prometheus at the load generator
host, copies `fleetwire-loadgen` and the CA bundle over, and runs
`fleetwire-chaos run -loadgen-host ...`. The script's header lists the other
settings (`SCENARIOS`, `STACK_BIND`, `REMOTE_DIR`, `LOADGEN_ADDR`); further
arguments go to `fleetwire-chaos run`. The stack stays published on the
address after the run: `make down`, or `make up` to bind to 127.0.0.1 again.

- The stack host needs key-based `ssh` to the load generator host, with its
  host key already accepted. The two need the same CPU architecture, clocks
  within 500 ms of each other (the runner refuses otherwise, because the
  recovery delay is measured across them), and a network where the load generator
  host reaches ports 18883, 8443 and 8444 of the stack host and the stack
  host reaches port 9466 of the load generator host. The load generator's
  `/metrics` and `/status` are plain HTTP: keep that network private.
- `dev-ca` never replaces an existing set. If `deploy/compose/secrets` was
  made without `STACK_ADDR`, the script stops and says so; replacing the set
  also replaces the keyring root key, so start from a fresh stack.
- The runner starts the load generator over `ssh` and passes the tenant
  token on its standard input, never on a command line. It copies
  `results.jsonl` and the load generator's log back for the checker, and
  deletes the devices' state on the load generator host after each check.
  The table names both machines and where the devices' state was.
- A scenario that fails before its check leaves the devices' state, private
  keys included, in the remote directory for inspection; the runner's log
  names it. Delete it when done.
- If the runner is killed outright (`kill -9`), the load generator keeps
  running. The next run refuses to start while it answers on port 9466:
  stop it on that host with `pkill -f 'fleetwire-loadgen run'`. Without `-f`,
  `pkill` matches nothing: Linux cuts the process name to 15 characters.

## Resources in the results

Each results file has a "Resources" table with, for every scenario, the mean
and peak CPU in cores, the peak memory and the peak backlog, over the time
from the moment every device ran until just before the load generator
stopped. The JSON file has the same figures under `rows[].resources`.

- The API, bridge, ingest, load generator and Prometheus are read from
  Prometheus. Backlog is Kafka records behind and devices with unpublished
  acks for ingest, unconfirmed messages for the bridge. `n/a` means
  Prometheus had no data.
- PostgreSQL, Kafka, Mosquitto, Toxiproxy, Docker and anything else on the
  stack host are read from `/proc` there ("stack host ..." rows), one row
  per container or process name, with one row for the whole host. The load
  generator host has only the load generator's own row.

## Profiling the bridge and ingest

Set `FLEETWIRE_PPROF=true` (flag `-pprof`) on the bridge or ingest to serve
Go's runtime profiles on the admin listener under `/debug/pprof/`. It is off
by default, and it is served only there, never on a device-facing port. The
command line (`/debug/pprof/cmdline`) is not served, because a password may
be in it. With the Compose stack:

```console
$ FLEETWIRE_PPROF=true make up
$ go tool pprof -seconds 30 http://127.0.0.1:9111/debug/pprof/profile   # ingest-1
$ go tool pprof http://127.0.0.1:9101/debug/pprof/heap                  # bridge-1
```

Anyone who can reach the admin listener can request a profile, and a CPU
profile slows the service while it runs, so profile a test stack only.

## Checking one device by hand

```console
$ bin/fleetwire-checker -device <id> -last-seq <n> [-gaps 100-180]
```

It reads the device's chunks from PostgreSQL as the runtime role, decrypts
them with the keyring, and exits 1 if any seq is missing or duplicated.

# 10,000 devices: why the recovery target was missed, and what we still do not know

## Symptom

On 23 November 2026, with 10,000 simulated devices, every reading was stored
exactly once, but none of the nine failure scenarios got back to a p99 delay
under 5 s within 10 minutes
([results](../results/2026-11-23T164507Z-8ffb129828b1.md)). The load generator,
the stack and the observability tools shared one m7i-flex.xlarge host (4 vCPU)
at a load average of 100 to 115.

## Hypothesis

Simulating the devices on the same host as the system under test caused the
saturation.

## Test

The load generator moved to a second host. Each host was a new m7i.xlarge
(4 vCPU, 16 GiB) in one availability zone, running commit `1c06649`, with the
devices' state on tmpfs. Three runs on a fresh stack: [run 1](../results/2026-12-30T210745Z-1c066493a205.md), [run 2](../results/2026-12-30T215702Z-1c066493a205.md), [run 3](../results/2026-12-30T225242Z-1c066493a205.md).

| Scenario | Recovery, run 1 | run 2 | run 3 | Missing | Duplicates |
|---|---:|---:|---:|---:|---:|
| network cut | 1m18s | 2m0s | 1m42s | 0 | 0 |
| network degraded | 7s | 9s | 9s | 0 | 0 |
| Mosquitto restart | 1m14s | 1m14s | 1m20s | 0 | 0 |
| one Kafka broker killed | 7s | 1m43s | 9s | 0 | 0 |
| all Kafka brokers stopped | 4m19s | 3m41s | 3m39s | 0 | 0 |
| PostgreSQL killed | 4m27s | 4m41s | 3m47s | 0 | 0 |
| bridge SIGKILL | 1m6s | 1m26s | 1m57s | 0 | 0 |
| ingest SIGKILL | 1m15s | 1m5s | 1m19s | 0 | 0 |
| agent SIGKILL | 1m2s | 1m4s | 1m8s | 0 | 0 |

All nine recover inside the 10-minute limit in all three runs. The stack host is
still close to its limit: all processes together averaged 2.7 to 3.6 of 4
cores, with peaks of 4.0.

Delay from collection to commit in the 60 s before each fault, run 3, read from
the run's Prometheus (seconds):

| Before scenario | p50 | p95 | p99 |
|---|---:|---:|---:|
| network cut | 2.51 | 5.65 | 7.46 |
| network degraded | 2.20 | 2.88 | 3.67 |
| Mosquitto restart | 2.19 | 2.68 | 3.45 |
| one Kafka broker killed | 2.19 | 2.81 | 3.72 |
| all Kafka brokers stopped | 2.18 | 2.57 | 3.26 |
| PostgreSQL killed | 14.20 | 28.42 | 29.68 |
| bridge SIGKILL | 2.23 | 4.59 | 7.27 |
| ingest SIGKILL | 2.35 | 7.07 | 9.43 |
| agent SIGKILL | 2.33 | 4.47 | 7.05 |

So at this scale p99 is not reliably under 5 s even without a fault. The high
window before the PostgreSQL scenario was not investigated.

## Controls: the hypothesis does not hold

If sharing a host were the cause, putting everything back on one host should bring
the failure back. It did not. Each row below is a single run of a subset of the
scenarios, so read them as direction, not as precise figures. The m7i.xlarge rows
ran on the former stack host after a reset ([tables](../results/2026-12-31T002800Z-controls.md)).

| Host and setup | Commit | network cut | bridge SIGKILL | ingest SIGKILL |
|---|---|---:|---:|---:|
| m7i.xlarge, one host | `1c06649` | 1m32s | 2m36s | 2m37s |
| m7i.xlarge, one host | `8ffb129` (the November code) | 1m45s | 1m38s | 2m40s |
| m7i-flex.xlarge, one host ([table](../results/2026-12-31T001032Z-1949231af333.md)) | `1949231` | 1m20s | 1m10s | 1m16s |
| m7i.xlarge, one host, Docker `userland-proxy` on | `1c06649` | 4m55s | 4m36s | not run |

A further run of the November code on a new m7i-flex.xlarge with the userland
proxy on was stopped after four scenarios, which recovered in 11 s to 1m54s.
Its log was not kept.

## What we know

- On the hosts used here, 10,000 devices recover within the limit, on one host or two.
- On m7i.xlarge, the two-host runs recovered sooner after a bridge or ingest
  kill (1m5s to 1m57s) than the one-host controls (1m38s to 2m40s). The single
  m7i-flex.xlarge control did not show this.
- Turning on Docker's userland proxy made recovery 1.8 to 3.2 times slower in
  one comparison. Turn it off (`"userland-proxy": false`) for load tests.
- The November failure was not reproduced by the old code, the flex instance
  type, or sharing one host.

## What we do not know

The cause of the November result. That host was a long-lived build machine with
MicroK8s and Juju installed besides the stack. Competing services there are a
candidate, but this was not tested, and that host's Docker settings were not
recorded. Result files now list CPU and memory per process, including the rest
of the host, so a repeat would show it.

---
orphan: true
---

# Plan: recover within the latency target at 10,000 devices

## Where we are

At 10,000 devices every reading is stored exactly once, but no failure scenario
returns to p99 under 5 s within 10 minutes. The load generator, the whole stack
and the observability tools shared 4 vCPUs at a load average of 100 to 115. The
same host kept up with 2,000 batches/s from 2,000 devices.

The leading hypothesis is that the cost of simulating 10,000 devices on the
system's own host causes the saturation. It is not proven.

## Steps

1. Change the Go module path and remaining references from `Ai-assistant-KIRA` to `redaalaarabi`. The old handle is unclaimed. Leave historical changelog links and published release identities accurate.
2. Make the load generator runnable on a second host: configurable addresses, matching certificate names, and one script that starts both sides.
3. Record per-process CPU, memory and backlog in each result file, and expose `pprof` on the bridge and ingest behind the admin listener only.
4. Baseline: three runs at 10,000 devices with the load generator on its own host.
5. Profile under load. Fix the largest cost first, one change at a time, each with a before and after measurement.
6. Three final runs. Publish p50, p95 and p99, recovery time per scenario, CPU and memory, missing and duplicate counts.
7. Write the postmortem in `docs/explanation/`: symptom, hypotheses, evidence, fix, what did not help.

## Done when

All nine scenarios recover within 10 minutes with 0 missing and 0 duplicates, or
the postmortem names the limiting resource with profile evidence. Either result
is publishable. A claim without a committed result file is not.

## Constraints

- Never weaken the recovery rule, the checker or the durability settings to pass.
- Benchmarks need two dedicated hosts. A shared sandbox cannot produce publishable numbers, so code changes and measurement runs are separate steps.

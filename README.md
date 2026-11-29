# canary-gate

A controller that walks a canary release up through 5%, 25%, 50% and 100% by changing the replica counts of two Deployments, and at every step decides one of: promote, hold, pause, or roll back. The decision comes from Prometheus (error-budget burn rate and p99 latency) and from the Kubernetes API (are the pods that should be Ready actually Ready).

It is a small Go program built on client-go and a hand-written Prometheus HTTP client. It has been run against the client-go fake clientset and an `httptest` Prometheus. It has not been run against a real cluster or a real Prometheus.

## How a release moves

```
Pending --Start--> Progressing --Advance--> Progressing ... --Complete--> Promoted
                      |   ^
                  Pause   Resume
                      v   |
                     Paused
Progressing or Paused --Rollback--> RolledBack      any non-terminal --Fail--> Failed
```

The state machine is in `internal/state` and is a plain transition table. Promoted, RolledBack and Failed accept nothing. A Paused rollout cannot jump to Promoted: it must Resume and pass its evaluations again.

Each tick the controller:

1. Re-applies the current step's replica split (this repairs drift, such as someone scaling the canary by hand).
2. Checks readiness: enough Ready pods on both Deployments for this step.
3. Asks the evaluator for a verdict: healthy, unhealthy or unknown.
4. Feeds the verdict to the gate, which applies the hysteresis and returns promote, hold, pause or rollback.
5. Makes the cluster change first and the state change second, so a failed write leaves the state machine where the cluster still is.

## What counts as healthy

Error budget, using the multi-window multi-burn-rate rule from the Google SRE workbook. With an objective of 99.9% the budget is 0.1% of requests. A burn rate of 1 spends exactly that budget over the 30 day period. Defaults, both pairs required to have both windows over the threshold:

| Long window | Short window | Burn rate | Share of the 30 day budget spent if it held |
|---|---|---|---|
| 1h | 5m | 14.4 | 2% |
| 6h | 30m | 6 | 5% |

`internal/slo` tests those two shares against the workbook's figures. The short window exists so the verdict clears soon after the errors stop.

Latency: p99 from `histogram_quantile(0.99, sum by (le) (rate(<metric>_bucket{...}[5m])))` against a configured ceiling.

Readiness: from the pod list, not from Deployment status. A pod counts when it is Running, not terminating and has `Ready=True`.

### Unknown is its own answer

Anything that stops the evaluator trusting a number makes the verdict **unknown**, and unknown never promotes. It pauses the rollout:

| Fault | What the evaluator does |
|---|---|
| Prometheus 5xx, connection error or timeout | unknown |
| Empty vector (no samples) | unknown |
| NaN or Inf (for example 0/0 with no traffic) | unknown |
| More than one series returned | unknown |
| Sample timestamp older than `maxStaleness` | unknown |
| Newest scrape of the canary older than `maxStaleness` | unknown |
| Error ratio outside [0, 1] | unknown |
| Pods not Ready | unknown |

One caveat on staleness. For an instant query such as `rate(...)`, Prometheus stamps the result with the evaluation time, so the sample timestamp check only bites for recording rules and plain selectors. That is why there is a second check, `max(timestamp(<requests metric>{selector}))`, which reads the time of the newest scrape. A canary that stopped being scraped is caught by that one.

A breach measured on good data still wins over missing data elsewhere: if the 1h and 5m windows are both over 14.4x, the verdict is unhealthy even when the 6h query timed out.

### Hysteresis

The gate counts consecutive evaluations per step:

- `healthyEvaluations` (default 3) consecutive healthy readings promote a step.
- `rollbackAfter` (default 2) consecutive unhealthy readings roll back.
- An unhealthy reading resets the healthy count. An unknown reading resets it too, but leaves the unhealthy count alone.
- Both counts reset on every step change.

An error rate that flaps between good and bad therefore never promotes and never trips the rollback count either. Something has to end that, and it is `stepTimeout`: a step that has not promoted within it is rolled back, whatever the reason. `TestFlappingErrorRateNeverPromotes` runs that case through the real evaluator and the controller.

## Replica split

Both Deployments share a fixed total, read from the stable Deployment when the rollout starts. The canary gets `ceil(total * percent / 100)` replicas, at least 1 and never all of them before step 100. At the start the canary Deployment must be at 0 replicas and stable at 2 or more.

The side that grows is scaled first, so capacity does not dip during a step. Rollback scales stable back to the original total first, then drains the canary, and only then marks the state RolledBack. If the restore write fails the state does not change and the next tick retries.

The canary Deployment gets two annotations, `canary-gate/state` and `canary-gate/step-percent`, so `kubectl describe` shows where the release is.

Traffic share is replica share. Nothing here talks to a service mesh or an ingress, so the percentages are only as accurate as your Service load balancing across pods.

## Run it

```
go build -o bin/canary-gate ./cmd/canary-gate

# check a config and print the PromQL it will send
bin/canary-gate -config examples/config.yaml -validate

# evaluate against a live cluster and Prometheus, change nothing
bin/canary-gate -config examples/config.yaml -dry-run

# for real
bin/canary-gate -config examples/config.yaml
```

Flags: `-config` (required), `-kubeconfig` (default: in-cluster, then `~/.kube/config`), `-dry-run`, `-validate`. Exit code 0 means promoted, 3 means the rollout ended rolled back or failed, 1 is any other error. See `examples/config.yaml` for every setting with comments. Unknown keys in the file are rejected.

Dry-run reads the cluster and writes nothing. It prints each change once, for example `dry-run: would set canary to 25% (state Progressing)`. Because the cluster never scales in dry-run, readiness is only checked against the stable fleet.

## Layout

```
cmd/canary-gate      flags, wiring, exit codes
internal/state       transition table and Machine
internal/slo         burn rate, budget share, alert pairs
internal/prom        Querier interface, HTTP client, Mock
internal/health      PromQL builders, evaluator, verdicts
internal/gate        hysteresis
internal/kube        replica split, scaling order, readiness
internal/controller  tick loop, dry-run actuator
internal/config      YAML, defaults, validation
```

## Tests

Numbers from `go test -race -count=1 -json ./...` on an Apple Silicon Mac with Go 1.27.1: 177 tests and subtests passed, 0 failed. Statement coverage per package from `go test -cover`: state 100%, slo 100%, gate 100%, config 96.0%, health 95.1%, kube 89.1%, controller 88.1%, prom 87.0%, cmd 78.3%.

- `internal/state`: every (state, event) pair, legal and illegal.
- `internal/prom`: the HTTP client against an `httptest` server (empty, ambiguous, NaN, Inf, 4xx, 5xx, HTML error pages, timeout, cancel), and a fuzz test on the response parser.
- `internal/health`: every fault in the table above, plus the burn-rate edge cases.
- `internal/kube` and `internal/controller`: against the client-go fake clientset, asserting the exact Deployment updates in order, rollback restoring stable, and drift repair.
- `cmd/canary-gate`: a dry-run end to end through the real Prometheus client and the fake clientset, asserting no update or patch is issued.

Reproduce: `go test -race -count=1 ./...` and `go test -run xxx -fuzz FuzzParse -fuzztime 20s ./internal/prom`. In a 20 second local fuzz run the parser executed about 1.75 million inputs and found nothing after the timestamp range check was added.

A real bug the tests caught: with an objective of 0.999, `1 - 0.999` is `0.0010000000000000009` in float64, so an error ratio of exactly 1.44% gave a burn of 14.399999999999991 and missed the 14.4 threshold. `Pair.Breached` now uses a relative tolerance of 1e-9.

## Limits

- State lives in memory. If the process restarts, it begins again at Pending. Init refuses to start while the canary has replicas, so you must scale the canary to 0 (or finish the release by hand) first.
- The controller does not change the image. Something else rolls the new version into the canary Deployment before it starts.
- Promoted means the canary ran at 100% and passed its evaluations. The stable Deployment is left at 0 replicas; renaming or swapping the roles for the next release is up to you.
- Failed means the controller stopped trying. It does not touch the cluster on the way out, so a Failed rollout can leave the canary partially scaled. Read the annotations and fix by hand.
- A canary that gets no traffic at a small step has an undefined error ratio (0/0), which is unknown, so it pauses and finally rolls back on timeout. A quiet service needs a larger first step or a load generator.
- Latency uses a single 5 minute window and a fixed ceiling. There is no comparison against the stable Deployment's own p99.
- No leader election, so run exactly one controller per release.
- Not exercised against a real cluster or a real Prometheus. The PromQL is built in `internal/health/queries.go` and printed by `-validate`; check it against your metric names and labels first.

## License

MIT, see LICENSE.

# hang-watcher

A **hang-detection sidecar** for LLM inference engines (vLLM and sglang).

It runs in the same pod as the engine, scrapes the engine's **local** `/metrics`
to decide whether it is still making progress, and exposes `/healthz`
(`200` healthy, `503` hung) for the **engine container's livenessProbe**.

**Division of labour**: the sidecar only *reports*. Killing and restarting is
left to the kubelet — the engine container's liveness probe fails, so the
kubelet restarts it; with a LeaderWorkerSet configured for
`RecreateGroupOnPodRestart` that restart recreates the whole group. The sidecar
**never calls the Kubernetes API and needs no RBAC**.

## Why a sidecar

An engine that is wedged usually still accepts TCP connections and still answers
a shallow `/health`. A centralized watchdog polling from outside sees a healthy
HTTP server and does nothing, while every request piles up behind a scheduler
that has stopped turning. Sitting inside the pod, the sidecar can read the
engine's own progress counters and make a per-pod decision, and it can hand the
verdict to the kubelet through the mechanism Kubernetes already has for this.

## How liveness is decided

Every poll scrapes `/metrics` and evaluates, in priority order:

1. **`/metrics` reachability** — unreachable (the engine's HTTP layer is gone)
   for longer than `stall_sec` → hang; refusing connections for longer than
   `gone_sec` → the engine is *gone* rather than hung, and the watcher resets to
   the startup exemption below. See
   [A long outage is not a hang](#a-long-outage-is-not-a-hang).
2. **`token_progress` grew** — the sum of the engine's token counters is higher
   than last poll → it is working, healthy.
3. **Log fast path** — progress frozen for at least `log_stall_sec` *and* the
   engine log showed a hang signature within `log_window_sec` → hang, without
   waiting out `stall_sec`. Two independent signals are confidence enough.
4. **KV cache rising (vLLM)** — progress is flat but `vllm:kv_cache_usage_perc`
   is climbing → prefill is allocating blocks, so the engine is computing →
   healthy. See below.
5. **Active probe** — progress is flat: ask the engine directly. A 2xx means it
   is alive; repeated failures spanning `stall_sec` confirm the hang.
6. **Idle exemption** — stalled with no in-flight requests and no probe
   configured → idle, healthy. A quiet night must not look like a hang.
7. **Startup exemption** — before `/metrics` has ever been scraped
   successfully, always healthy. Model loading is the startupProbe's job.
8. **Warm-up grace** — for `warmup_sec` after the engine first became ready,
   every verdict above is still computed and logged but **not acted on**:
   `/healthz` stays 200. See below.

### The two engine-specific blind spots

Both of these were found on real hardware, and both are the same shape: *a
counter that looks like a progress signal but only moves when a request
finishes*.

**sglang**: `generation_tokens_total` and `prompt_tokens_total` are incremented
only when a request completes. A single 200-second deep-reasoning request at low
concurrency therefore leaves every counter frozen, and a perfectly healthy
instance is declared hung. Fixed by also counting
`sglang:realtime_tokens_total`, which is incremented on **every forward pass**,
plus `sglang:cuda_graph_passes_total` as a redundant second leg.

**vLLM**: during **prefill**, *no* progress metric moves at all.
`generation_tokens_total` advances per decode step but not during prefill;
`prompt_tokens_total` books the whole prompt at once when prefill ends (verified
with a real 1M-token prompt: flat for ten seconds, then over a million tokens
inside a single two-second sample); and `iteration_tokens_total`, despite the
name, is accounted per request output. An exhaustive scan of every metric two
vLLM builds expose (88 and 108 series) found no iteration-level counter at all.

For vLLM the sidecar therefore tracks `vllm:kv_cache_usage_perc` as a **separate
leg that only counts increases**. Chunked prefill allocates KV blocks per chunk,
so the gauge climbs steadily while the token counters are flat. It is deliberately
*not* summed into `token_progress`: that sum is stateless and assumes monotonic
counters, whereas this is a gauge that *drops* when requests release their
blocks — mixed in, a wedged engine whose clients are timing out one by one would
reset the stall timer on every release and never be declared hung. A decrease
only re-baselines; it never counts as progress.

The two legs are complementary and neither works alone: during healthy decode
the KV gauge is flat for many seconds at a time, because a request only
allocates once every few hundred tokens.

### Why the probe fires on every stalled poll

An earlier version probed **once**, after progress had been frozen for the full
`stall_sec`, and a single timeout was enough to declare the hang. But once that
verdict lands, the kubelet needs only `failureThreshold × period` to start
killing, so the next poll's conclusion arrives at the same moment as the kill —
the chance to reverse the decision was illusory. Any unlucky timeout (a GC
pause, a blip, one slow response) could kill a healthy engine.

Probing every stalled poll gives consecutive-failure semantics for free, without
changing the kill condition: a successful probe really runs a forward pass, that
forward advances `token_progress`, and the stall timer resets. So the stall timer
can only reach `stall_sec` if **every** probe in that window failed — while the
verdict still lands at `stall_sec`, exactly as before.

A constraint worth respecting when tuning: keep
`active_probe_timeout_sec + poll_interval_sec` well under `stall_sec`.
Raising the probe timeout does not make false kills less likely — it makes them
*more* likely, by leaving room for fewer independent failures.

### Consequence of coupling engine liveness to the sidecar

The engine's liveness probe points at the sidecar, so if the sidecar dies, is
OOM-killed, or starts slowly, the probe cannot connect and a **healthy engine
gets restarted**. The binary is a static Go executable that restarts in under a
second and uses around 10Mi in practice, so the usual grace period is ample —
but do not set its memory limit too tight (64Mi is a reasonable floor).

### A long outage is not a hang

The hang state has exactly one exit: a successful `/metrics` scrape. That is
fine for a hang, where the engine is up and merely stuck, but not for an engine
that is *gone* -- and the two are indistinguishable from the outside, because
both look like a refused connection.

It matters because `/healthz` usually backs the engine container's
`livenessProbe`. If the watcher keeps answering 503 while a replacement engine
loads its model, liveness reads that 503 the moment the engine's port opens and
kills it -- before it is warm enough to serve the one scrape that would clear
the state. The next attempt repeats, once per model load, indefinitely. Only a
human restarting the sidecar breaks the loop, and nothing about the pod looks
wrong in the meantime.

Only a **connection-level** failure counts -- refused, DNS. A non-200
or a scrape timeout proves the engine's HTTP layer is up and merely
unscrapeable, which is wedged rather than gone, and wedged is what this sidecar
exists to restart. The distinction matters because re-arming needs a successful
scrape: applied to an engine that answers but cannot be scraped, the reset would
hand the decision to a `startupProbe` that Kubernetes disabled when the
container first started, and nothing would restart the engine or raise the state
again. A loading engine has no listener at all, so it refuses connections, which
is exactly the case the reset is for.

A *dial* timeout -- a dropped SYN, an unroutable address -- is counted with the
answers rather than with the refusals, even though nothing answered. It cannot be
told apart from a wedged handler from this side, and erring that way only keeps
the outage a hang, which is the state that still restarts the engine.

So after `gone_sec` of connection-level unreachability the watcher stops calling
it a hang and drops back to the startup exemption: `/healthz` returns 200 and `startupProbe`
owns the decision again, which is the probe that should own a loading engine.
Detection is not weakened -- whatever this sidecar could do about a hang it did
`stall_sec` into the outage, long before `gone_sec`. The state is reported as
`gone` until a scrape succeeds, so an engine that is genuinely missing still
reads differently from one that has never been up.

`warmup_sec` does not cover this: it is measured from `readyAt`, which is only
set by a successful scrape, so an engine the watcher has never seen has no
grace period to inherit.

Three consequences worth knowing before you tune it:

- **`gone_sec` is not "no extra kills".** The outage clock runs from the first
  failed scrape and is only cleared by a successful one, so it accumulates
  across container restarts. An engine whose load is shorter than `gone_sec`
  still ends the loop, but not on the first attempt: each kill adds its load
  time to the same outage until the threshold is reached. A ten-minute load
  against the default 1800 converges after about three.
- **Point `ENGINE_URL` at localhost or the pod IP, not a Service name.** A name
  that fails to resolve is a connection-level failure, so it is counted with
  refusals: an engine that is up behind `gone_sec` of broken DNS would be reset
  to the startup exemption rather than restarted. The sidecar is meant to scrape
  the engine in its own pod, where there is nothing to resolve.
- **If you use this sidecar for monitoring rather than liveness,** an alert
  keyed on the 503 resolves itself after `gone_sec`, because the verdict is no
  longer a hang. The `gone` state and its growing duration remain on
  `/healthz`; key the alert on those instead.

## Configuration

Environment variables (fixed at startup):

| Variable | Default | Meaning |
|---|---|---|
| `ENGINE_URL` | `http://127.0.0.1:8050` | the local engine. Keep it on localhost or the pod IP -- see the note under [A long outage is not a hang](#a-long-outage-is-not-a-hang) about name resolution |
| `LISTEN` | `:9090` | where `/healthz` is served |
| `CONFIG_FILE` | `/etc/hang-watcher/config.json` | ConfigMap mount point |
| `LOG_FILE` | *(unset)* | engine log path or glob; unset disables the log fast path |
| `LOG_HANG_PATTERN` | *(built-in)* | single regex; replaces the default rather than adding to it |

ConfigMap keys — **all hot-reloaded**: edit, `kubectl apply`, and the sidecar
picks the change up on its next poll. No pod roll. Only a code or image change
needs one.

| Key | Default | Meaning |
|---|---|---|
| `poll_interval_sec` | 5 | `/metrics` scrape period |
| `stall_sec` | 30 | how long progress may stay frozen before a hang is declared |
| `metrics_timeout_sec` | 10 | `/metrics` scrape timeout |
| `warmup_sec` | 600 | grace period after ready during which hangs are logged, not acted on |
| `gone_sec` | 1800 | how long `/metrics` may stay *connection-level* unreachable before the engine is treated as gone and the watcher resets to the startup exemption; a non-200 or timeout stays a hang. Always raised above `stall_sec`; zero or negative means this default, so there is no off switch -- set it very large |
| `active_probe_enabled` | `true` | ask the engine before declaring a hang |
| `active_probe_path` | `/health_generate` | probe path; for vLLM use `/v1/completions` |
| `active_probe_method` | `GET` | `GET` or `POST` |
| `active_probe_body` | `""` | request body for `POST` (e.g. a one-token completion) |
| `active_probe_timeout_sec` | 5 | probe timeout |
| `log_stall_sec` | 30 | short stall threshold, used only when the log agrees |
| `log_window_sec` | 120 | how recent a log signature must be to count |

`log_file` and `log_hang_pattern` can also be set in the ConfigMap, but unlike
everything else they are **not** hot-reloaded — the log tailer is constructed at
startup, so changing them needs a pod roll.

The defaults are not arbitrary. They come from tuning against a real hang
(SIGSTOP on the engine process) on a test cluster, which brought the time from
hang to the caller's connection being cut from over 420 seconds down to about
50: `stall 30 + poll ≤5 + probe 5 + kubelet liveness 2×5 + process exit`. The
built-in defaults, `deploy/configmap.yaml` and any chart that ships this sidecar
should agree, so that running the binary with no ConfigMap behaves like a full
deployment.

### Why a warm-up grace period

A restart is not cheap: the engine has to load the model again, which for a
large one is tens of minutes. That cost has to be weighed against detecting a
hang a few minutes earlier, and in the first minutes after readiness the balance
is clearly on the side of waiting.

Those minutes are also when a healthy engine is least likely to look healthy.
`/metrics` becomes reachable as soon as the HTTP server is up, but cuda graph
capture, the first long prefills and the KV pool filling out all come after
that, and any of them can freeze `token_progress` past `stall_sec`.

Measured on kimi-k3 (2026-09-30): first `/metrics` at 12:40:38, the log fast
path declared a hang at 12:44:18, and the container was killed — three minutes
and forty seconds of life, paid for with a 27-minute reload. Nothing was wrong
with the detection; the verdict was simply acted on too early.

During the grace period the state machine keeps running and a suppressed verdict
is logged in full, prefixed `warmup-`. That matters: a grace period that hid the
evidence would turn a real fault into silence. Readiness is unaffected — the
engine's own readinessProbe still takes a wedged pod out of the endpoints, so a
genuinely dead engine stops receiving traffic either way. The grace period only
defers the **restart**.

The clock restarts when the engine does, detected by its token counters going
backwards. A brief scrape failure does **not** restart it: `firstFail` is set by
a single failed scrape, so treating a recovery as a restart would let an engine
that flaps every nine minutes renew the grace period forever and never be
declared hung.

## Deployment

See `deploy/` — a ConfigMap plus two reference examples, one for a Deployment
and one for a LeaderWorkerSet. Adapt names, ports and image before applying.

Two things matter:

- The **livenessProbe goes on the engine container** (that is what gets
  restarted) but its `httpGet` points at the **sidecar's port 9090** — same pod,
  same network namespace.
- **Keep a startupProbe.** It gates model loading, which can take twenty
  minutes, and without it the engine is killed before it ever serves.

| | after liveness fails | extra configuration |
|---|---|---|
| **Deployment** (single pod) | the engine container restarts | none |
| **LeaderWorkerSet** | the leader restarts → whole group is recreated | `restartPolicy: RecreateGroupOnPodRestart` |

One sidecar and one probe cover both; LWS only adds the switch that turns a
single-pod restart into a group recreation.

## Engine identity: `GET /engine`

A client that keeps state tied to one engine process -- a prefill/decode router
holding KV-transfer sessions with its workers, for example -- needs to know when
that process was replaced. Watching the pod does not tell it: the kubelet
restarts the engine container in place, and the pod, its IP and its endpoints
all stay the same. The sidecar already scrapes the engine every poll, so it
reports which instance it is looking at, on the same port as `/healthz`:

```console
$ curl -s http://<pod-ip>:9090/engine
{"engine_id":"pst-1791943641.29","started_at":"2026-10-14T02:07:21.29Z","source":"process_start_time",
 "restarts":1,"watcher_started_at":"2026-10-14T01:52:10.48Z"}
```

Before the engine has been identified it answers `503`, so "not known yet" can
never be mistaken for an id.

- `engine_id` changes exactly when the engine process is replaced. **Compare
  this**, not `started_at`.
- `started_at` is the engine's start time (UTC), as well as it can be known.
- `restarts` is how many times this sidecar has seen the engine replaced since
  `watcher_started_at`, the sidecar's own start. It starts again from 0 when the
  sidecar restarts, so it reads well for a person; a client deciding whether
  to act should compare `engine_id`.
- `source` says where `engine_id` and `started_at` came from, and so how far
  each can be trusted:

| `source` | taken from | `started_at` | `engine_id` survives a sidecar restart |
|---|---|---|---|
| `process_start_time` | `process_start_time_seconds` (vLLM) | the engine's own start time | yes |
| `startup_fingerprint` | sglang's `startup_time_seconds` / `startup_cuda_graph_time_seconds` (sglang >= 0.5.19) | when this sidecar first saw the instance | yes |
| `observed` | neither available; minted by the sidecar, renewed when token counters go backwards | when this sidecar first saw the instance | **no** |

sglang publishes no start timestamp, only how long each startup phase took.
Those durations are set once per process and measured to the nanosecond, so two
processes practically never report the same set, and together they serve as a
fingerprint -- but they cannot say *when* the process started. A scrape need
not carry all of them (some phases are reported late, and a body cut off at the
read limit loses the tail), so only a series seen before with a different value
counts as a new process; series joining or missing do not.

With `observed`, a restarted sidecar reports a new id for the same engine, and
an engine restarted while idle (counters at 0 before and after) goes unnoticed;
treat it as advisory. The sidecar logs a warning when it falls back to it.

**vLLM with `--api-server-count` > 1 ends up on `observed`.** vLLM then runs
its metrics in multiprocess mode (it sets `PROMETHEUS_MULTIPROC_DIR` itself,
and so does any deployment that sets it by hand), and that registry has no
process collector, so `process_start_time_seconds` is not exported.

Why not read the engine process the way `ps` does: containers in a pod have
separate pid namespaces, so the sidecar's `/proc` holds only its own processes.
`shareProcessNamespace` would change that, but it makes the pause container
pid 1, and engine charts commonly rely on the engine being pid 1 of its
container -- a preStop hook that signals pid 1 and then kills every other
process it can see would take down the whole pod.

A restart detected this way puts the watcher back into its startup state (a
fresh baseline and warm-up grace period from the new instance's first scrape).
Counter regression, the only signal before, misses an engine that was idle or
whose new process outran the old count within one poll.

## Build and test

```bash
go test ./...                        # verdict state machine and /metrics parsing
CGO_ENABLED=0 go build -o hang-watcher .
docker build -t hang-watcher:dev .
```

`smoke_test.sh`, `smoke_probe_test.sh` and `smoke_engine_test.sh` run the real binary against a fake
engine and assert end-to-end behaviour, including the case a unit test cannot
reach: that a *single* probe failure does not flip `/healthz` to 503.

## License

Apache-2.0. See [LICENSE](LICENSE).

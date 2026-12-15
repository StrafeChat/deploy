# Load and soak harness

`strafe-load` drives a StrafeChat instance through its public surface only (REST under
`/api`, the gateway at `/gateway/events`) the way clients do, and measures what comes back.
The workflow `.github/workflows/load-soak.yml` runs it against this repository's compose stack
with replicas, Caddy in front and LiveKit, then writes a results artifact.

## What it does

1. **Ramp.** Registers N accounts and signs them in, creates S spaces with R text rooms and
   an invite each, opens one gateway socket per account, then has every account join its
   space by invite. It records how long the `SPACE_CREATE` takes to arrive on the already
   open socket (the live subscription grant).
2. **Steady state.** Every account posts messages at a Poisson rate (default one per 10 s on
   average) into a random room of its space and reads recent history about once a minute.
   Each message carries its send time, so every member's socket can measure send to
   receive latency. The harness also counts how many deliveries it should see (members with
   a live socket when the send was acknowledged) against how many arrive.
3. **Presence.** Every 10 s the space owner lists members. An account that has held one
   socket continuously across the probe must not be reported offline, whatever happens to
   the gateway replicas. After the run every socket is closed and, 45 s later, nobody may
   still be online.
4. **Chaos.** `-chaos OFFSET=COMMAND` runs a shell command that long into the steady phase
   (CI uses `docker kill` and `docker start` on one API and one gateway replica). Samples are
   attributed to a phase: `ramp`, `steady`, `fault` (from the first command to
   `-fault-window` after the last) and `recovery`. A socket that drops reconnects like a
   client (back-off with jitter, no resume) and the time from the drop to READY is recorded.

It exits non-zero, and lists why, when the steady phase had any 5xx or network error, any
unexpected socket drop or fewer than 99.9 % of expected deliveries, when presence was wrong,
or when accounts did not reconnect. Errors during the fault phase are reported, not failed.

Outputs: `results.json` (per phase latency p50/p95/p99/max, status counts, throughput,
delivery ratio, reconnect times, a 10 s timeline, chaos log) and a Markdown summary on stdout.
`tools/sampler.py` records container CPU/memory, open fds and threads, and Redis memory, ops,
keys, online set and gateway node registry; `tools/report.py` joins them; `tools/livekit.py`
runs the LiveKit scenario (`lk perf load-test` rooms across two nodes, one killed halfway,
probe room creation until it works again).

## Running it against your own instance

```
cd load && go build -o strafe-load .
./strafe-load -url https://localhost -insecure -users 200 -steady 25m -out results.json
```

Safety:

- It refuses any host but localhost unless you pass `-allow-remote`. Do that only for an
  instance you own and can throw away or wipe: it creates hundreds of accounts and spaces
  that stay behind unless you pass `-cleanup`, which deletes the spaces and accounts it made
  at the end (best effort). A staging copy of your stack is the right target; production is
  not.
- The instance must allow registration without a captcha, email verification or an instance
  invite (`CAPTCHA=false`, `EMAIL_VERIFICATION=false`, `INVITE_ONLY=false`); the harness
  checks `GET /api/` and stops otherwise. Do not weaken a real instance for it.
- Start small (`-users 50 -steady 3m`) and read the numbers before raising it. The harness
  and the stack share the machine in CI, so its own CPU is part of the result; from another
  machine you measure the instance alone.

## Rate limits

Nothing in the product is switched off. The relevant limits are per client address:
`/auth/register` and `/auth/login` allow 10 a minute each, so one address can create about
ten accounts a minute (200 accounts would take over 20 minutes and mostly measure the
limiter). A message send is limited per account (15 per 10 s), which the default rate
stays far under, and creating a space (5 a minute) is per account.

`-spread-ips` gives each account its own `X-Forwarded-For` (198.18.0.0/15, the benchmark
range) so the per-address limiter sees many clients. That works only when the proxy trusts
the sender: in this stack Caddy trusts private ranges (`TRUSTED_PROXIES` default), and on a
runner the connection reaches it from Docker's private bridge address. On an internet-facing
instance a public client's header is ignored, which is why this does not weaken anything.
Without it, expect `429` on register and login; the harness waits out `Retry-After`. The
workflow first proves the limiter is live by sending 12 sign-ins from one address and
requiring a 429.

## Reading the numbers

- `delivery` latency is from just before the send request to the event arriving on another
  member's socket, so it includes the REST call itself.
- Percentiles come from a log-bucketed histogram with about 5 % resolution.
- There is no goroutine count: the Go processes expose none. fds and threads of PID 1 are
  the leak signal from outside.

## Not covered

Browsers (no TLS/WebSocket quirks of real clients, no E2EE: rooms are plain), attachments,
federation, push, voice signalling through the API (the LiveKit scenario drives LiveKit
directly, not the API's voice module and not end-to-end-encrypted media), multi-host
deployments, and a multi-node Scylla.

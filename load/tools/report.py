#!/usr/bin/env python3
"""Combine the harness results, the resource samples and the container logs into report.md.

usage: report.py --results results.json --samples samples.jsonl --logs logdir --out report.md
Standard library only.
"""
import argparse, json, re, statistics, os, glob, datetime


def ts(s):
    return datetime.datetime.fromisoformat(s.replace("Z", "+00:00")).timestamp()


def med(xs):
    xs = [x for x in xs if x is not None]
    return statistics.median(xs) if xs else None


def fmt(x, d=1):
    return "-" if x is None else f"{x:.{d}f}"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--results", required=True)
    ap.add_argument("--samples", required=True)
    ap.add_argument("--logs", required=True)
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    res = json.load(open(a.results))
    samples = [json.loads(l) for l in open(a.samples) if l.strip()]
    docker = [s for s in samples if s["kind"] == "docker"]
    redis = [s for s in samples if s["kind"] == "redis"]
    steady0 = ts(res["steady_started"])
    steady = [p for p in res["phases"] if p["name"] == "steady"]
    end_steady = steady0 + (steady[0]["duration_s"] if steady else 0)
    out = []
    w = out.append

    # ---- containers
    w("## Containers (CPU is percent of one core)\n")
    w("| container | CPU avg | CPU peak | mem first quarter MiB | mem last quarter MiB | mem peak MiB | growth |\n|---|---:|---:|---:|---:|---:|---:|")
    names = sorted({n for s in docker for n in s["containers"]})
    window = [s for s in docker if steady0 <= s["t"] <= end_steady]
    q = max(1, len(window) // 4)
    for n in names:
        series = [(s["t"], s["containers"][n]) for s in window if n in s["containers"]]
        if not series:
            continue
        cpu = [c["cpu"] for _, c in series]
        mem = [c["mem_mb"] for _, c in series]
        first, last = med(mem[:q]), med(mem[-q:])
        g = (last - first) / first * 100 if first else None
        w(f"| {n} | {fmt(sum(cpu)/len(cpu))} | {fmt(max(cpu))} | {fmt(first)} | {fmt(last)} | {fmt(max(mem))} | {fmt(g)}% |")
    w("\nGrowth compares the median of the first and last quarter of the steady phase. A replica that was killed and restarted has a shorter series and starts low, so read its growth with that in mind.\n")

    # ---- fds / threads
    procs = sorted({n for s in docker for n in s["procs"]})
    if procs:
        w("## Open file descriptors and threads (PID 1)\n")
        w("| container | fds first | fds last | fds peak | threads first | threads last | threads peak |\n|---|---:|---:|---:|---:|---:|---:|")
        for n in procs:
            ser = [s["procs"][n] for s in window if n in s["procs"]]
            if not ser:
                continue
            f = [x["fds"] for x in ser]; t = [x["threads"] for x in ser]
            w(f"| {n} | {fmt(med(f[:q]),0)} | {fmt(med(f[-q:]),0)} | {max(f)} | {fmt(med(t[:q]),0)} | {fmt(med(t[-q:]),0)} | {max(t)} |")
        w("")

    # ---- redis
    rw = [s for s in redis if steady0 <= s["t"] <= end_steady]
    if rw:
        r = max(1, len(rw) // 4)
        w("## Redis\n")
        w("| metric | first quarter | last quarter | peak |\n|---|---:|---:|---:|")
        for k, label in [("used_memory_mb", "used memory MiB"), ("rss_mb", "RSS MiB"), ("keys", "keys"), ("ops_per_sec", "ops/s"), ("clients", "clients"), ("online", "online-presence set"), ("gateway_nodes", "gateway nodes")]:
            v = [s.get(k) for s in rw]
            vv = [x for x in v if x is not None]
            w(f"| {label} | {fmt(med(v[:r]),1)} | {fmt(med(v[-r:]),1)} | {fmt(max(vv) if vv else None,1)} |")
        cmds = [(s["t"], s["commands_total"]) for s in rw if s.get("commands_total")]
        if len(cmds) > 1:
            w(f"\nAverage commands/s over the steady phase: {(cmds[-1][1]-cmds[0][1])/(cmds[-1][0]-cmds[0][0]):.0f}.\n")

    # ---- chaos
    if res.get("chaos"):
        w("## Replica failure\n")
        w("| at (steady+s) | command | exit |\n|---:|---|---|")
        for c in res["chaos"]:
            w(f"| {c['at_steady_s']:.0f} | `{c['command']}` | {c.get('error') or 'ok'} |")
        w("")
        tl = res.get("timeline") or []
        for c in res["chaos"]:
            if "kill" not in c["command"]:
                continue
            t0 = c["at_steady_s"]
            win = [p for p in tl if t0 - 10 <= p["t_s"] <= t0 + 90]
            if win:
                w(f"Window after `{c['command'][-40:]}`: {sum(p['send_errors'] for p in win)} failed sends, {sum(p['disconnects'] for p in win)} socket drops, "
                  f"sockets min {min(p['sockets'] for p in win)}, delivered {sum(p['delivered'] for p in win)} (10 s buckets).")
            if "stargate" in c["command"] or "gateway" in c["command"]:
                tk = ts(c["started"])
                after = [s for s in redis if s["t"] >= tk]
                reaped = next((s["t"] - tk for s in after if s.get("gateway_nodes") is not None and s["gateway_nodes"] < 2), None)
                w(f"\nGateway node registry: {fmt(reaped,0)} s from the kill until `presence:nodes` held one node (2 s sampling; the design target is about 40 s).")
        w("")

    # ---- logs
    w("## Server logs\n")
    w("| service | lines | error/panic lines |\n|---|---:|---:|")
    top = {}
    for f in sorted(glob.glob(os.path.join(a.logs, "*.log"))):
        n = os.path.basename(f)[:-4]
        lines = errs = 0
        for l in open(f, errors="replace"):
            lines += 1
            if re.search(r'"level":\s*"(error|fatal|panic)"|\bpanic\b|level=error|\bERROR\b|\bfatal\b', l, re.I):
                errs += 1
                key = re.sub(r"\d{6,}|[0-9a-f]{16,}|\d+\.\d+\.\d+\.\d+|\d{4}-\d\d-\d\dT[\d:.]+Z?", "#", l.strip())[:220]
                top.setdefault(n, {}).setdefault(key, 0)
                top[n][key] += 1
        w(f"| {n} | {lines} | {errs} |")
    for n, d in top.items():
        w(f"\nMost frequent error lines in `{n}`:\n")
        for k, v in sorted(d.items(), key=lambda kv: -kv[1])[:8]:
            w(f"- {v}x `{k}`")
    w("")
    open(a.out, "w").write("\n".join(out))


main()

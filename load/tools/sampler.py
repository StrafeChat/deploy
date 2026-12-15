#!/usr/bin/env python3
"""Resource sampler for a compose stack under load.

Every 10 s: CPU and memory of every container in the compose project (`docker stats`), and
for the API and gateway containers the open file descriptors and threads of PID 1 (the Go
processes expose no goroutine count; fds and threads are what a leak shows up in from the
outside). Every 2 s: Redis memory, ops/s, key count, the online-presence set and the
gateway node registry. One JSON object per line, appended to --out until SIGTERM.

Standard library only. Read-only: it never writes to the stack it watches.
"""
import argparse, json, re, signal, subprocess, sys, threading, time

stop = threading.Event()
signal.signal(signal.SIGTERM, lambda *_: stop.set())
signal.signal(signal.SIGINT, lambda *_: stop.set())
lock = threading.Lock()


def sh(args, timeout=30):
    try:
        return subprocess.run(args, capture_output=True, text=True, timeout=timeout).stdout
    except Exception:
        return ""


def containers(project):
    out = sh(["docker", "ps", "--filter", f"label=com.docker.compose.project={project}", "--format", "{{.Names}}"])
    return [n for n in out.split() if n]


UNITS = {"B": 1, "KiB": 1024, "MiB": 1024**2, "GiB": 1024**3, "kB": 1000, "MB": 1000**2, "GB": 1000**3}


def mem_bytes(s):
    m = re.match(r"([\d.]+)\s*([A-Za-z]+)", s.strip())
    return float(m.group(1)) * UNITS.get(m.group(2), 1) if m else 0.0


def stats_loop(project, out, every):
    while not stop.is_set():
        t = time.time()
        rec = {"t": t, "kind": "docker", "containers": {}, "procs": {}}
        for line in sh(["docker", "stats", "--no-stream", "--format", "{{json .}}"] + containers(project), 60).splitlines():
            try:
                d = json.loads(line)
            except ValueError:
                continue
            rec["containers"][d["Name"]] = {
                "cpu": float(d["CPUPerc"].rstrip("%") or 0),
                "mem_mb": round(mem_bytes(d["MemUsage"].split("/")[0]) / 1024**2, 1),
                "pids": int(d.get("PIDs") or 0),
            }
        for name in rec["containers"]:
            if "equinox-api" in name or "equinox-stargate" in name or "nebula" in name:
                o = sh(["docker", "exec", name, "sh", "-c", "echo $(ls /proc/1/fd | wc -l) $(ls /proc/1/task | wc -l)"], 10).split()
                if len(o) == 2 and all(x.isdigit() for x in o):
                    rec["procs"][name] = {"fds": int(o[0]), "threads": int(o[1])}
        with lock:
            out.write(json.dumps(rec) + "\n"); out.flush()
        stop.wait(max(0.5, every - (time.time() - t)))


def redis_loop(project, out, every):
    name = None
    while not stop.is_set():
        t = time.time()
        if name is None:
            names = [n for n in containers(project) if n.endswith("-redis-1") and "livekit" not in n]
            name = names[0] if names else None
        if name:
            script = ("redis-cli INFO memory; redis-cli INFO stats; redis-cli INFO clients; "
                      "echo dbsize:$(redis-cli DBSIZE | tr -dc 0-9); "
                      "echo online:$(redis-cli SCARD equinox:presence:online); "
                      "echo nodes:$(redis-cli SCARD equinox:presence:nodes)")
            txt = sh(["docker", "exec", name, "sh", "-c", script], 10)
            kv = dict(l.strip().split(":", 1) for l in txt.splitlines() if ":" in l)
            def num(k):
                try: return float(kv[k])
                except Exception: return None
            rec = {"t": t, "kind": "redis",
                   "used_memory_mb": (num("used_memory") or 0) / 1024**2,
                   "rss_mb": (num("used_memory_rss") or 0) / 1024**2,
                   "ops_per_sec": num("instantaneous_ops_per_sec"),
                   "commands_total": num("total_commands_processed"),
                   "clients": num("connected_clients"),
                   "rejected": num("rejected_connections"),
                   "keys": num("dbsize"), "online": num("online"), "gateway_nodes": num("nodes")}
            with lock:
                out.write(json.dumps(rec) + "\n"); out.flush()
        stop.wait(max(0.2, every - (time.time() - t)))


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--project", required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--docker-every", type=float, default=10)
    ap.add_argument("--redis-every", type=float, default=2)
    a = ap.parse_args()
    with open(a.out, "a") as f:
        th = [threading.Thread(target=stats_loop, args=(a.project, f, a.docker_every)),
              threading.Thread(target=redis_loop, args=(a.project, f, a.redis_every))]
        for x in th: x.start()
        for x in th: x.join()

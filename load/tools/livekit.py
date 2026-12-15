#!/usr/bin/env python3
"""LiveKit scenario: media load and node failure against the stack's own LiveKit.

1. A second LiveKit node joins the stack's cluster Redis (the stack runs with
   COMPOSE_PROFILES=voice,voice-cluster and LIVEKIT_REDIS_ADDRESS set).
2. `lk perf load-test` (livekit/livekit-cli) runs --rooms rooms with publishers and
   subscribers for --duration, from containers on the compose network.
3. Halfway through, the second node is killed. Once a second the script asks the stack's
   LiveKit (through Caddy, /livekit/twirp, as the API does) to create a room, and records
   how long creates fail and how many participants remain listed.
4. The load-test containers' logs (their summary tables carry packet loss and bitrate) are
   saved and the totals written to --out.

Needs: docker, LIVEKIT_API_KEY, LIVEKIT_API_SECRET, LIVEKIT_REDIS_PASSWORD in the environment.
Standard library only.
"""
import argparse, base64, hashlib, hmac, json, os, re, ssl, subprocess, time, urllib.request

CLI_IMAGE = "livekit/livekit-cli:v3.0.1"
SERVER_IMAGE = "livekit/livekit-server:v1.14.0"


def sh(args, timeout=120):
    r = subprocess.run(args, capture_output=True, text=True, timeout=timeout)
    return r.returncode, r.stdout + r.stderr


def b64(b):
    return base64.urlsafe_b64encode(b).rstrip(b"=").decode()


def token(key, secret):
    now = int(time.time())
    h = b64(json.dumps({"alg": "HS256", "typ": "JWT"}).encode())
    p = b64(json.dumps({"iss": key, "nbf": now - 10, "exp": now + 600, "video": {"roomCreate": True, "roomList": True, "roomAdmin": True}}).encode())
    sig = hmac.new(secret.encode(), f"{h}.{p}".encode(), hashlib.sha256).digest()
    return f"{h}.{p}.{b64(sig)}"


CTX = ssl.create_default_context(); CTX.check_hostname = False; CTX.verify_mode = ssl.CERT_NONE


def twirp(base, key, secret, method, body, timeout=5):
    req = urllib.request.Request(f"{base}/twirp/livekit.RoomService/{method}", data=json.dumps(body).encode(),
                                 headers={"Authorization": "Bearer " + token(key, secret), "Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=timeout, context=CTX) as r:
        return json.load(r)


def cpu(names):
    code, out = sh(["docker", "stats", "--no-stream", "--format", "{{.Name}} {{.CPUPerc}}"] + names, 30)
    d = {}
    for l in out.splitlines():
        p = l.split()
        if len(p) == 2:
            try: d[p[0]] = float(p[1].rstrip("%"))
            except ValueError: pass
    return d


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--project", required=True)
    ap.add_argument("--base", default="https://localhost/livekit")
    ap.add_argument("--rooms", type=int, default=4)
    ap.add_argument("--video-publishers", type=int, default=2)
    ap.add_argument("--audio-publishers", type=int, default=2)
    ap.add_argument("--subscribers", type=int, default=6)
    ap.add_argument("--duration", type=int, default=180)
    ap.add_argument("--logs", required=True)
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    key, secret, rpw = os.environ["LIVEKIT_API_KEY"], os.environ["LIVEKIT_API_SECRET"], os.environ["LIVEKIT_REDIS_PASSWORD"]
    net = f"{a.project}_default"
    os.makedirs(a.logs, exist_ok=True)
    res = {"rooms": a.rooms, "per_room": {"video_publishers": a.video_publishers, "audio_publishers": a.audio_publishers, "subscribers": a.subscribers}, "duration_s": a.duration}

    node1 = [n for n in sh(["docker", "ps", "--filter", f"label=com.docker.compose.project={a.project}", "--format", "{{.Names}}"])[1].split() if "livekit" in n and "redis" not in n][0]
    node2 = f"{a.project}-livekit2"
    cfg = f"""port: 7880
rtc:
  tcp_port: 7881
  port_range_start: 50000
  port_range_end: 50200
  use_external_ip: false
keys:
  {key}: {secret}
redis:
  address: livekit-redis:6379
  password: "{rpw}"
webhook:
  api_key: {key}
  urls:
    - http://equinox-api:4000/voice/webhook
room:
  empty_timeout: 60
  departure_timeout: 10
logging:
  level: warn
"""
    sh(["docker", "rm", "-f", node2])
    code, out = sh(["docker", "run", "-d", "--name", node2, "--network", net, "-e", "LIVEKIT_CONFIG=" + cfg, SERVER_IMAGE, "--config", "/etc/livekit.yaml"])
    print("node2:", code, out.strip()[:200])
    time.sleep(8)

    lk = []
    for i in range(a.rooms):
        name = f"{a.project}-lk{i}"
        sh(["docker", "rm", "-f", name])
        code, out = sh(["docker", "run", "-d", "--name", name, "--network", net, "-e", f"LIVEKIT_API_KEY={key}", "-e", f"LIVEKIT_API_SECRET={secret}",
                        "-e", "LIVEKIT_LEGACY_AUTH=1", CLI_IMAGE, "perf", "load-test", "--url", "http://livekit:7880", "--room", f"load-{i}",
                        "--video-publishers", str(a.video_publishers), "--audio-publishers", str(a.audio_publishers),
                        "--subscribers", str(a.subscribers), "--num-per-second", "2", "--video-resolution", "medium", "--duration", f"{a.duration}s"])
        lk.append(name)
        print("lk", i, code, out.strip()[:80])

    t0 = time.time()
    kill_at = a.duration * 0.5
    killed = None
    series = []
    probe_fail = []
    probe_ok_after = None
    n = 0
    cpu_series = []
    while time.time() - t0 < a.duration + 15:
        now = time.time() - t0
        if killed is None and now >= kill_at:
            sh(["docker", "update", "--restart=no", node2]); sh(["docker", "kill", node2])
            killed = now
            print(f"killed {node2} at +{now:.0f}s")
        try:
            rooms = twirp(a.base, key, secret, "ListRooms", {})["rooms"] if True else []
            parts = sum(int(r.get("num_participants", 0)) for r in rooms)
            series.append({"t": round(now, 1), "rooms": len(rooms), "participants": parts})
        except Exception as e:
            series.append({"t": round(now, 1), "error": str(e)[:80]})
        if killed is not None:
            try:
                n += 1
                twirp(a.base, key, secret, "CreateRoom", {"name": f"probe-{n}", "empty_timeout": 10})
                if probe_ok_after is None:
                    probe_ok_after = now - killed
            except Exception as e:
                probe_fail.append(round(now - killed, 1))
                probe_ok_after = None
        if int(now) % 6 == 0:
            cpu_series.append({"t": round(now, 1), **cpu([node1] + ([node2] if killed is None else []))})
        time.sleep(1)

    pre = [s["participants"] for s in series if "participants" in s and s["t"] < (killed or 1e9) and s["t"] > 20]
    post = [s for s in series if "participants" in s and killed is not None and s["t"] > killed]
    res["participants_before_kill_median"] = sorted(pre)[len(pre) // 2] if pre else None
    res["killed_at_s"] = killed
    res["create_room_failures_after_kill_s"] = probe_fail
    res["create_room_recovered_after_s"] = probe_ok_after
    if post and res["participants_before_kill_median"]:
        target = 0.9 * res["participants_before_kill_median"]
        back = next((s["t"] - killed for s in post if s["participants"] >= target and s["t"] > killed + 2), None)
        res["participants_back_to_90pct_after_s"] = back
        res["participants_min_after_kill"] = min(s["participants"] for s in post)
        res["participants_last"] = post[-1]["participants"]
    res["series"] = series
    res["cpu_percent_series"] = cpu_series

    summaries = {}
    for name in lk:
        time.sleep(1)
        _, log = sh(["docker", "logs", name], 60)
        open(os.path.join(a.logs, name + ".log"), "w").write(log)
        summaries[name] = "\n".join(log.splitlines()[-25:])
        m = re.findall(r"(\d+(?:\.\d+)?)%", log[-3000:])
        summaries[name + "_percents_in_tail"] = m[-12:]
        sh(["docker", "rm", "-f", name])
    res["load_test_tails"] = summaries
    sh(["docker", "rm", "-f", node2])
    json.dump(res, open(a.out, "w"), indent=2)
    print(json.dumps({k: v for k, v in res.items() if k not in ("series", "cpu_percent_series", "load_test_tails")}, indent=2))


main()

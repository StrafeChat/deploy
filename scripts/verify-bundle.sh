#!/usr/bin/env sh
# Check a release bundle before running it: that it was signed by this repository's release
# workflow, and that this checkout and .env build exactly what it names.
#
#   scripts/verify-bundle.sh bundle.json
#
# Needs the GitHub CLI (gh attestation verify), python3 with PyYAML, git and docker.
set -eu
bundle=${1:?usage: scripts/verify-bundle.sh bundle.json}
cd "$(dirname "$0")/.."

echo "== signature"
gh attestation verify "$bundle" --repo StrafeChat/deploy \
  --signer-workflow StrafeChat/deploy/.github/workflows/release-bundle.yml

echo "== this checkout and .env"
python3 - "$bundle" <<'PY'
import json, os, re, subprocess, sys
import yaml
b = json.load(open(sys.argv[1]))
bad = []
head = subprocess.run(["git", "rev-parse", "HEAD"], capture_output=True, text=True).stdout.strip()
if head != b["deploy"]["commit"]:
    bad.append(f"this checkout is {head[:12]}, the bundle is deploy {b['deploy']['commit'][:12]} - check out v{b['deploy']['version']}")
if subprocess.run(["git", "diff", "--quiet", "HEAD", "--", "docker-compose.yml", "livekit-node", "images", "Caddyfile"]).returncode:
    bad.append("compose files, images/ or the Caddyfile have local changes")
if not b.get("strict"):
    bad.append("this is a candidate's dry-run bundle (not strict): it may name branches")
env = {}
if os.path.exists(".env"):
    for line in open(".env"):
        m = re.match(r"^\s*([A-Z_][A-Z0-9_]*)=(.*)$", line)
        if m:
            env[m.group(1)] = m.group(2).strip().strip('"').strip("'")
for url, e in b["sources"].items():
    var = e["override_variable"]
    if env.get(var):
        bad.append(f"{var} in .env overrides {url}#{e['ref']} (bundle commit {e['commit'][:12]})")
for compose in ["docker-compose.yml", "livekit-node/docker-compose.yml"]:
    doc = yaml.safe_load(open(compose))
    for name, svc in doc.get("services", {}).items():
        key = name if compose == "docker-compose.yml" else f"{compose}:{name}"
        if "image" in svc and key in b["images"]:
            ref = svc["image"]
            entry = b["images"][key]
            allowed = [entry["digest"]]
            # ${SCYLLA_IMAGE:-...}: what this instance's .env chooses, else compose's fallback.
            # Either the release's image or the fallback (an instance not yet upgraded) is fine.
            m = re.match(r"^\$\{([A-Z_][A-Z0-9_]*):-([^}]+)\}$", ref)
            if m:
                ref = env.get(m.group(1)) or m.group(2)
                if "fallback" in entry:
                    allowed.append(entry["fallback"]["digest"])
            if not any(ref.endswith("@" + d) for d in allowed):
                bad.append(f"{key}: compose pulls {ref}, the bundle pins {' or '.join(allowed)}")
if bad:
    print("\n".join("MISMATCH: " + x for x in bad))
    sys.exit(1)
print(f"ok: deploy {b['deploy']['version']} - sources and images match the signed bundle")
PY

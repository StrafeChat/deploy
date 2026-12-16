#!/usr/bin/env python3
"""Write the release bundle: everything one deploy version runs, pinned to what it is.

A bundle names, for this deploy revision:
  - each StrafeChat service built from source: its repository, the ref compose builds by
    default, the commit that ref is, and the version that commit declares;
  - each service built from this repository (images/): the tree it is built from, and the
    digests its base images resolved to when the bundle was made;
  - each third-party image compose pulls: its reference and the digest it is pinned to.

The release workflow signs the file it writes (a GitHub artifact attestation), so an
operator can check a bundle came from this repository's workflow and compare it with what
they run (scripts/verify-bundle.sh).

  release-bundle.py [--strict] [--out bundle.json]

--strict is for a release: every source ref must be a tag or a commit, never a branch, and
every pulled image must be pinned by digest. Without it (a candidate's dry run) moving refs
are resolved and recorded as such.

Needs git, docker (buildx imagetools, to read digests from the registry) and PyYAML.
"""
import argparse
import datetime
import json
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parent.parent
COMPOSE_FILES = ["docker-compose.yml", "livekit-node/docker-compose.yml"]
# Where each component repository declares its version.
VERSION_FILES = {
    "equinox": "internal/buildinfo/VERSION",
    "nebula": "internal/buildinfo/VERSION",
    "web.strafe.chat": "package.json",
}
SRC_DEFAULT = re.compile(r"^\$\{(?P<var>[A-Z_]+):-(?P<url>[^#}]+)#(?P<ref>[^}]+)\}$")
SHA = re.compile(r"^[0-9a-f]{40}$")


def run(*args, cwd=ROOT):
    return subprocess.run(args, cwd=cwd, check=True, capture_output=True, text=True).stdout.strip()


def fail(msg):
    print(f"release-bundle: {msg}", file=sys.stderr)
    sys.exit(1)


def resolve_ref(url, ref):
    """The commit a ref is, and whether the ref is a tag, branch or commit."""
    if SHA.match(ref):
        return ref, "commit"
    out = run("git", "ls-remote", url, f"refs/tags/{ref}", f"refs/tags/{ref}^{{}}", f"refs/heads/{ref}")
    refs = dict(reversed(line.split("\t")) for line in out.splitlines() if line)
    if f"refs/tags/{ref}^{{}}" in refs:  # annotated tag: the commit it points at
        return refs[f"refs/tags/{ref}^{{}}"], "tag"
    if f"refs/tags/{ref}" in refs:
        return refs[f"refs/tags/{ref}"], "tag"
    if f"refs/heads/{ref}" in refs:
        return refs[f"refs/heads/{ref}"], "branch"
    fail(f"{url}#{ref} does not exist")


def declared_version(url, commit):
    m = re.match(r"https://github.com/([^/]+/[^/.]+)(\.git)?$", url)
    if not m:
        return None
    repo = m.group(1)
    path = VERSION_FILES.get(repo.split("/")[1])
    if not path:
        return None
    raw = f"https://raw.githubusercontent.com/{repo}/{commit}/{path}"
    try:
        with urllib.request.urlopen(raw, timeout=30) as r:
            body = r.read().decode()
    except urllib.error.HTTPError as e:
        if e.code == 404:
            return None  # that commit predates the version file
        raise
    return json.loads(body)["version"] if path.endswith(".json") else body.strip()


_digests = {}


def image_digest(ref):
    """The registry digest of an image reference (the multi-platform index when there is one)."""
    if ref not in _digests:
        last = None
        for attempt in range(4):  # registries throttle and time out now and then
            p = subprocess.run(["docker", "buildx", "imagetools", "inspect", ref, "--format", "{{json .Manifest}}"],
                               capture_output=True, text=True)
            if p.returncode == 0:
                _digests[ref] = json.loads(p.stdout)["digest"]
                break
            last = p.stderr.strip()
            time.sleep(2 * (attempt + 1))
        else:
            fail(f"could not read the digest of {ref}: {last}")
    return _digests[ref]


def dockerfile_bases(path):
    bases = []
    for line in Path(path).read_text().splitlines():
        m = re.match(r"^FROM\s+(\S+)", line.strip(), re.I)
        if m and m.group(1).lower() != "scratch":
            bases.append(m.group(1))
    return bases


IMAGE_VARIABLE = re.compile(r"^\$\{(?P<var>[A-Z_][A-Z0-9_]*):-(?P<default>[^}]+)\}$")


def env_example():
    """KEY=value pairs from .env.example: what setup.sh gives a new instance."""
    values = {}
    for line in (ROOT / ".env.example").read_text().splitlines():
        if re.match(r"^[A-Z_][A-Z0-9_]*=", line):
            k, v = line.split("=", 1)
            values[k] = v
    return values


def check_pin(problems, key, ref, digest, strict):
    pinned = ref.split("@", 1)[1] if "@" in ref else None
    if pinned and pinned != digest:
        problems.append(f"{key}: pinned {pinned} but the registry serves {digest} for it")
    if strict and not pinned:
        problems.append(f"{key}: {ref} is not pinned by digest")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--strict", action="store_true")
    ap.add_argument("--out", default="bundle.json")
    args = ap.parse_args()

    bundle = {
        "bundle_format": 1,
        "deploy": {
            "version": (ROOT / "VERSION").read_text().strip(),
            "commit": run("git", "rev-parse", "HEAD"),
        },
        "strict": args.strict,
        "generated_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "sources": {},
        "local_builds": {},
        "images": {},
    }
    problems = []

    for compose in COMPOSE_FILES:
        doc = yaml.safe_load((ROOT / compose).read_text())
        for name, svc in (doc.get("services") or {}).items():
            key = f"{compose}:{name}" if compose != "docker-compose.yml" else name
            build = svc.get("build")
            if build:
                ctx = build["context"] if isinstance(build, dict) else build
                m = SRC_DEFAULT.match(ctx)
                if m:
                    url, ref = m.group("url"), m.group("ref")
                    entry = bundle["sources"].get(url)
                    if entry is None:
                        commit, kind = resolve_ref(url, ref)
                        entry = {
                            "override_variable": m.group("var"),
                            "ref": ref,
                            "ref_kind": kind,
                            "commit": commit,
                            "version": declared_version(url, commit),
                            "services": [],
                        }
                        bundle["sources"][url] = entry
                        if args.strict and not entry["version"]:
                            problems.append(f"{url}@{commit[:12]} declares no version")
                        if args.strict and kind == "branch":
                            problems.append(f"{url}#{ref} is a branch; a release builds a tag or a commit")
                    entry["services"].append(key)
                    continue
                path = (ROOT / compose).parent / ctx
                rel = path.resolve().relative_to(ROOT)
                tree = run("git", "rev-parse", f"HEAD:{rel}")
                bundle["local_builds"][key] = {
                    "context": str(rel),
                    "tree": tree,
                    "bases": {b: image_digest(b) for b in dockerfile_bases(path / "Dockerfile")},
                }
                continue
            ref = svc.get("image")
            if not ref:
                continue
            # An image chosen in .env (scylla's SCYLLA_IMAGE): record what a new instance runs,
            # .env.example's value, and the compose fallback an instance without the setting
            # keeps. Both must be pinned and both must match the registry.
            entry = {}
            m = IMAGE_VARIABLE.match(ref)
            if m:
                var, fallback = m.group("var"), m.group("default")
                ref = env_example().get(var) or fallback
                entry = {"override_variable": var, "fallback": {"ref": fallback, "digest": image_digest(fallback)}}
                check_pin(problems, f"{key} (fallback)", fallback, entry["fallback"]["digest"], args.strict)
            digest = image_digest(ref)
            check_pin(problems, key, ref, digest, args.strict)
            bundle["images"][key] = {"ref": ref, "digest": digest, **entry}

    if problems:
        for p in problems:
            print(f"release-bundle: {p}", file=sys.stderr)
        sys.exit(1)
    Path(args.out).write_text(json.dumps(bundle, indent=2, sort_keys=True) + "\n")
    print(f"wrote {args.out}: {len(bundle['sources'])} source repositories, "
          f"{len(bundle['local_builds'])} local builds, {len(bundle['images'])} pulled images")


if __name__ == "__main__":
    main()

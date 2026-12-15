#!/usr/bin/env python3
"""Record component source identities; this is not artifact or compatibility certification."""
import argparse
import json
from pathlib import Path
import subprocess
import sys

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument('--workspace', type=Path, default=Path(__file__).resolve().parents[2])
parser.add_argument('--require-clean', action='store_true')
parser.add_argument('--stable', action='store_true', help='reject candidates as well as dirty sources')
parser.add_argument('--output', type=Path)
args = parser.parse_args()
repos = ('equinox', 'web.strafe.chat', 'nebula', 'deploy', 'desktop', 'mobile', 'strafe.js')
components = {}
errors = []
for repo in repos:
    base = args.workspace / repo
    def git(*values):
        return subprocess.check_output(['git', '-C', str(base), *values], text=True).strip()
    try:
        if repo in ('equinox', 'nebula'):
            version = (base / 'internal/buildinfo/VERSION').read_text().strip()
        elif repo == 'deploy':
            version = (base / 'VERSION').read_text().strip()
        else:
            version = json.loads((base / 'package.json').read_text())['version']
        dirty = bool(git('status', '--porcelain'))
        item = {'version': version, 'revision': git('rev-parse', 'HEAD'), 'dirty': dirty}
        if repo in ('desktop', 'mobile'):
            item['web_revision'] = git('ls-tree', 'HEAD', 'web').split()[2]
        components[repo] = item
        if (args.require_clean or args.stable) and dirty:
            errors.append(f'{repo}: local modifications or untracked files')
        if args.stable and '-' in version:
            errors.append(f'{repo}: {version} is a prerelease')
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as error:
        errors.append(f'{repo}: cannot establish source identity: {error}')
if errors:
    print('\n'.join(errors), file=sys.stderr)
    sys.exit(1)
result = json.dumps({'kind': 'source-inventory', 'artifact_validation': 'not-performed', 'components': components}, indent=2) + '\n'
if args.output:
    args.output.write_text(result)
else:
    print(result, end='')

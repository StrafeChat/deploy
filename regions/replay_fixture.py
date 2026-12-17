#!/usr/bin/env python3
"""Synthetic closed-input replay experiment, NOT a production CDC consumer.

Full log scans and a frozen manifest deliberately avoid claiming a safe time cursor.
SQLite effects are local synthetic receipts; no gateway, user content or push is sent.
"""
import argparse
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys


def rows(path):
    result = {}
    for line in Path(path).read_text().splitlines():
        if not line.strip().startswith('{'):
            continue
        row = json.loads(line)
        # Stable CDC row identity includes stream and sequence, not just timestamp.
        identity = json.dumps([row['cdc$stream_id'], row['cdc$time'],
                               row['cdc$batch_seq_no']], separators=(',', ':'))
        if row['cdc$operation'] != 2 or row['cdc$end_of_batch'] is not True:
            raise ValueError('fixture accepts only complete single-row INSERT batches')
        if identity in result and result[identity] != row:
            raise ValueError('conflicting duplicate row')
        result[identity] = row
    return result


def consume(snapshot, manifest, database, crash):
    observed = rows(snapshot)
    expected = json.loads(Path(manifest).read_text())
    # This detects loss from a previously observed, CLOSED manifest only. Unknown
    # writes, stream generations and late writes require a real discovery protocol.
    if not expected or any(observed.get(key) != value for key, value in expected.items()):
        print('FENCED: known input missing or changed; fresh authoritative rebuild required')
        return 42
    db = sqlite3.connect(database)
    db.executescript('''
        PRAGMA journal_mode=WAL;
        PRAGMA synchronous=FULL;
        CREATE TABLE IF NOT EXISTS effects (id TEXT PRIMARY KEY, marker TEXT NOT NULL);
        CREATE TABLE IF NOT EXISTS checkpoints (id TEXT PRIMARY KEY);
    ''')
    for identity, row in sorted(expected.items()):
        if db.execute('SELECT 1 FROM checkpoints WHERE id=?', (identity,)).fetchone():
            continue
        if crash == 'before-effect':
            os._exit(73)
        # Idempotent synthetic effect is durable BEFORE progress is recorded.
        with db:
            db.execute('INSERT OR IGNORE INTO effects VALUES (?,?)', (identity, row['value']))
        if crash == 'after-effect':
            os._exit(73)
        with db:
            db.execute('INSERT INTO checkpoints VALUES (?)', (identity,))
        if crash == 'after-checkpoint':
            os._exit(73)
    db.close()
    return 0


def invoke(snapshot, manifest, database, crash='none'):
    return subprocess.run([sys.executable, __file__, 'consume', str(snapshot),
                           str(manifest), str(database), '--crash', crash],
                          check=False).returncode


def rehearse(snapshot, work):
    work = Path(work)
    expected = rows(snapshot)
    assert {row['value'] for row in expected.values()} == {
        'captured-before-reader', 'captured-with-dallas-down',
        'captured-with-germany-down'}, 'not all acknowledged fixture changes captured'
    assert len(expected) == 3, 'unexpected fixture row count'
    manifest = work / 'replay-manifest.json'
    manifest.write_text(json.dumps(expected, indent=2) + '\n')
    passed = []
    for crash in ('before-effect', 'after-effect', 'after-checkpoint'):
        database = work / f'replay-{crash}.sqlite'
        assert invoke(snapshot, manifest, database, crash) == 73
        assert invoke(snapshot, manifest, database) == 0
        assert invoke(snapshot, manifest, database) == 0
        with sqlite3.connect(database) as db:
            assert db.execute('SELECT COUNT(*) FROM effects').fetchone()[0] == len(expected)
            assert db.execute('SELECT COUNT(*) FROM checkpoints').fetchone()[0] == len(expected)
            actual = dict(db.execute('SELECT id,marker FROM effects'))
            assert actual == {key: row['value'] for key, row in expected.items()}
        passed.append(f'restart_{crash}_replays_without_duplicate_synthetic_effects')
    # Missing known history must fence even when some rows were checkpointed.
    missing = work / 'replay-missing.txt'
    missing.write_text('')
    database = work / 'replay-after-effect.sqlite'
    with sqlite3.connect(database) as db:
        before = list(db.iterdump())
    assert invoke(missing, manifest, database) == 42
    with sqlite3.connect(database) as db:
        assert list(db.iterdump()) == before
    passed.append('missing_known_history_fences_without_advancing')
    (work / 'replay-result.json').write_text(json.dumps({
        'input_rows': len(expected), 'passed': passed,
        'scope': 'closed synthetic manifest, full scans, local SQLite effects only',
        'not_certified': ['open stream completeness', 'late writes', 'generation discovery',
                          'distributed checkpoint ownership', 'external effect idempotence',
                          'authorization and READY replay', 'WAN or production delivery']
    }, indent=2) + '\n')
    print('\n'.join(passed))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=['rehearse', 'consume', 'manifest'])
    parser.add_argument('snapshot')
    parser.add_argument('target')
    parser.add_argument('database', nargs='?')
    parser.add_argument('--crash', choices=['none', 'before-effect', 'after-effect', 'after-checkpoint'], default='none')
    args = parser.parse_args()
    if args.mode == 'rehearse':
        rehearse(args.snapshot, args.target)
    elif args.mode == 'manifest':
        captured = rows(args.snapshot)
        assert captured, 'cannot establish manifest from empty input'
        Path(args.target).write_text(json.dumps(captured, indent=2) + '\n')
    else:
        sys.exit(consume(args.snapshot, args.target, args.database, args.crash))

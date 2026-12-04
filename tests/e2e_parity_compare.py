#!/usr/bin/env python3
"""Compare two runs written by e2e_parity.sh: sent messages, the group
config they left behind, and the bot log, step by step.

Timings, temp paths and request ids are normalised. Within a step, lines are
compared as a multiset, because independent workers may interleave their
lines differently from run to run.
"""
from __future__ import annotations

import collections
import json
import re
import sys
from pathlib import Path

_NORMALISE = [
    (re.compile(r"/tmp/[^\s'\"]+"), "<tmp>"),
    (re.compile(r"\b[0-9a-f]{32}\b"), "<hex>"),
    (re.compile(r"(?<![\w.])-?\d+\.\d+(?=s?\b)"), "<num>"),
    (re.compile(r"\b(pid|ts|bytes|\w+_ms)=\d+"), r"\1=<n>"),
]


_LINE_START = re.compile(r"(?=\[bot\] )")


def normalise(line):
    for pattern, repl in _NORMALISE:
        line = pattern.sub(repl, line)
    return line


def steps(path):
    out = collections.OrderedDict()
    current = "startup"
    out[current] = []
    for raw in Path(path).read_text(encoding="utf-8", errors="replace").splitlines():
        if raw.startswith("=== step "):
            current = raw[len("=== step "):]
            out[current] = []
            continue
        # Python's print() writes the text and the newline separately, so
        # two threads can splice lines; split them apart again.
        for part in _LINE_START.split(raw):
            if part.strip():
                out[current].append(normalise(part))
    return out


def outbox(path):
    p = Path(path)
    if not p.exists():
        return []
    rows = []
    for line in p.read_text(encoding="utf-8").splitlines():
        item = json.loads(line)
        item.pop("ts", None)
        rows.append(item)
    return rows


def main(left, right):
    ok = True
    a, b = outbox(f"{left}/outbox.jsonl"), outbox(f"{right}/outbox.jsonl")
    if a != b:
        ok = False
        print("outbox differs:")
        for i in range(max(len(a), len(b))):
            x = a[i] if i < len(a) else None
            y = b[i] if i < len(b) else None
            if x != y:
                print(f"  [{i}] python={json.dumps(x, ensure_ascii=False)}")
                print(f"  [{i}] other ={json.dumps(y, ensure_ascii=False)}")
    else:
        print(f"outbox: {len(a)} messages match")
    ga = json.loads(Path(f"{left}/groups.after.json").read_text(encoding="utf-8"))
    gb = json.loads(Path(f"{right}/groups.after.json").read_text(encoding="utf-8"))
    if ga != gb:
        ok = False
        print("groups.json differs:")
        print("  python:", json.dumps(ga, ensure_ascii=False, sort_keys=True)[:2000])
        print("  other :", json.dumps(gb, ensure_ascii=False, sort_keys=True)[:2000])
    else:
        print("groups.json: match")
    la, lb = steps(f"{left}/bot.log"), steps(f"{right}/bot.log")
    for name in list(dict.fromkeys(list(la) + list(lb))):
        ca = collections.Counter(la.get(name, []))
        cb = collections.Counter(lb.get(name, []))
        if ca == cb:
            print(f"log step {name}: {sum(ca.values())} lines match")
            continue
        ok = False
        print(f"log step {name} differs:")
        for line in sorted((ca - cb).elements()):
            print(f"  - {line}")
        for line in sorted((cb - ca).elements()):
            print(f"  + {line}")
    print("PARITY PASS" if ok else "PARITY FAIL")
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1], sys.argv[2]))

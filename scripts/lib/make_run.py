#!/usr/bin/env python3
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
"""The `-run` selector a make recipe passes to `go test` for one package.

  make -n <target> [VAR=...] | python3 -I scripts/lib/make_run.py <pkg>

Reads the dry run on stdin. Every line that names <pkg>, <pkg>/ or <pkg>/... as a word, and does not start with `echo`,
must carry a -run (or -run=) flag. Prints its value, or (R1)|(R2)|... when several lines name the package, so the one
pattern selects what all of them select. Exit 1 when no line names <pkg>, a naming line has no -run, or one will not
split into words. The consumer's own recipe is the only source of the selector, and the Makefile is never edited for it.
"""
import shlex
import sys


def run_flag(words):
    """The value of the last -run / -run= flag in words, or None."""
    value = None
    for i, w in enumerate(words):
        if w == "-run" and i + 1 < len(words):
            value = words[i + 1]
        elif w.startswith("-run="):
            value = w[len("-run="):]
    return value


def main(pkg, text):
    names = {pkg, pkg + "/", pkg + "/..."}
    found = []
    for line in text.splitlines():
        if pkg not in line:
            continue
        try:
            words = shlex.split(line)
        except ValueError as err:
            sys.exit(f"make_run.py: cannot split a line that mentions {pkg}: {err}: {line[:200]}")
        if not words or words[0] == "echo" or not names.intersection(words):
            continue
        value = run_flag(words)
        if value is None:
            sys.exit(f"make_run.py: a line naming {pkg} has no -run: {line[:200]}")
        found.append(value)
    if not found:
        sys.exit(f"make_run.py: no line of the dry run names {pkg}")
    print(found[0] if len(found) == 1 else "|".join(f"({r})" for r in found))


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    main(sys.argv[1], sys.stdin.read())

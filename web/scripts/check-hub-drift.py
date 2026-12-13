#!/usr/bin/env python3
"""Fail loudly if bownser web/ has drifted from the shipped hub copy.

The live hardchats ui/api ship from the projects-hub tree
(~/workspace/vercel-apps/projects-hub/hardchats + api/bouncer).
After a hub deploy, that exact shipped copy is synced back here
(web/hardchats + web/api/bouncer) so bownser stays a truthful
standalone source. This check compares the two trees file by file
(sha256) and exits nonzero listing every missing, extra, or
differing file.

Usage:
    web/scripts/check-hub-drift.py [--hub ~/workspace/vercel-apps/projects-hub]

Run it from anywhere; the web/ tree is located relative to this
script. The hub tree only exists on the vm, so on the box this
needs the hub path passed in or the trees compared after a sync.
"""

import argparse
import hashlib
import os
import sys

PAIRS = [
    ("hardchats", os.path.join("hardchats")),
    (os.path.join("api", "bouncer"), os.path.join("api", "bouncer")),
]


def tree_hashes(root):
    out = {}
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames.sort()
        for name in sorted(filenames):
            path = os.path.join(dirpath, name)
            rel = os.path.relpath(path, root)
            digest = hashlib.sha256()
            with open(path, "rb") as fh:
                for chunk in iter(lambda: fh.read(65536), b""):
                    digest.update(chunk)
            out[rel] = digest.hexdigest()
    return out


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--hub",
        default=os.path.expanduser("~/workspace/vercel-apps/projects-hub"),
        help="projects-hub tree the live hardchats ships from",
    )
    args = parser.parse_args()

    web_root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    problems = []

    for hub_rel, web_rel in PAIRS:
        hub_dir = os.path.join(args.hub, hub_rel)
        web_dir = os.path.join(web_root, web_rel)
        if not os.path.isdir(hub_dir):
            problems.append(f"hub tree missing: {hub_dir}")
            continue
        if not os.path.isdir(web_dir):
            problems.append(f"web tree missing: {web_dir}")
            continue
        hub = tree_hashes(hub_dir)
        web = tree_hashes(web_dir)
        for rel in sorted(set(hub) | set(web)):
            label = os.path.join(web_rel, rel)
            if rel not in web:
                problems.append(f"missing in web/: {label}")
            elif rel not in hub:
                problems.append(f"extra in web/: {label}")
            elif hub[rel] != web[rel]:
                problems.append(f"differs: {label}")

    if problems:
        print("hardchats hub/web drift detected:")
        for problem in problems:
            print(f"  {problem}")
        print("sync the shipped hub hardchats/ + api/bouncer/ into "
              "web/ (or land the change in the hub first), then re-run.")
        return 1

    print("hardchats hub/web copies in sync")
    return 0


if __name__ == "__main__":
    sys.exit(main())

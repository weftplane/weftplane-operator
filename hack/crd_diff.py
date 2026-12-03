#!/usr/bin/env python3
"""Compare pinned CRDs against an upstream render (kagent drift guard R1/R2).

Both arguments are a directory of YAML files or a single (multi-document)
YAML file. Every CustomResourceDefinition document is indexed by metadata
name; non-CRD documents (Helm plumbing, Namespace, ...) are ignored, as are
files that fail to parse — a rendered chart can contain templated probes.

Before comparing, each CRD is normalized: volatile/ownership metadata
(annotations, labels, timestamps, managedFields, ...) and status are
dropped. The spec itself — the contract — is compared whole.

Output is a unified diff per drifted CRD plus ADDED/REMOVED markers; empty
output means no drift. Always exits 0: the nightly workflow signals drift
via the output file and a GitHub issue, never via exit status.
"""

import argparse
import difflib
import pathlib
import sys

import yaml

DROPPED_METADATA = (
    "annotations",
    "labels",
    "creationTimestamp",
    "generation",
    "managedFields",
    "resourceVersion",
    "selfLink",
    "uid",
)


def normalize(doc):
    doc = dict(doc)
    meta = dict(doc.get("metadata") or {})
    for field in DROPPED_METADATA:
        meta.pop(field, None)
    doc["metadata"] = meta
    doc.pop("status", None)
    return doc


def load_crds(path):
    p = pathlib.Path(path)
    files = [p] if p.is_file() else sorted(list(p.rglob("*.yaml")) + list(p.rglob("*.yml")))
    crds = {}
    for f in files:
        try:
            docs = list(yaml.safe_load_all(f.read_text()))
        except yaml.YAMLError as exc:
            print(f"skipping unparsable {f}: {exc}", file=sys.stderr)
            continue
        for doc in docs or []:
            if not isinstance(doc, dict) or doc.get("kind") != "CustomResourceDefinition":
                continue
            name = (doc.get("metadata") or {}).get("name") or "<unnamed>"
            if name in crds:
                print(f"duplicate CRD {name} in {f}; keeping the last", file=sys.stderr)
            crds[name] = normalize(doc)
    return crds


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--pinned", required=True)
    ap.add_argument("--upstream", required=True)
    args = ap.parse_args()

    pinned = load_crds(args.pinned)
    upstream = load_crds(args.upstream)

    out = []
    for name in sorted(set(pinned) | set(upstream)):
        if name not in pinned:
            out.append(f"=== ADDED in upstream: {name}")
            continue
        if name not in upstream:
            out.append(f"=== REMOVED in upstream: {name}")
            continue
        old = yaml.safe_dump(pinned[name], sort_keys=True).splitlines()
        new = yaml.safe_dump(upstream[name], sort_keys=True).splitlines()
        diff = list(difflib.unified_diff(old, new, fromfile=f"pinned/{name}", tofile=f"upstream/{name}"))
        if diff:
            out.append(f"=== DRIFT: {name}")
            out.extend(diff)
    sys.stdout.writelines(line.rstrip("\n") + "\n" for line in out)


if __name__ == "__main__":
    main()

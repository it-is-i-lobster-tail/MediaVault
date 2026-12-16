#!/usr/bin/env python3
"""Check settled NeptoneD HA routing from a saved kubectl JSON List.

Reads snapshots only. This cannot prove database or node fencing.
"""
import argparse
import json
from pathlib import Path


def require(condition, message):
    if not condition:
        raise ValueError(message)


def inspect(snapshot, statefulset, active_active=False):
    items = snapshot["items"]
    owners = [d for d in items if d["kind"] == "StatefulSet" and d["metadata"]["name"] == statefulset]
    require(len(owners) == 1, "expected one matching StatefulSet")
    owner = owners[0]
    ns = owner["metadata"]["namespace"]
    spec = owner["spec"]
    strategy = "RollingUpdate" if active_active else "OnDelete"
    count = spec["replicas"]
    require(count >= 2 if active_active else count == 2, "invalid replica count for HA mode")
    expected = count if active_active else 1
    require(spec["updateStrategy"]["type"] == strategy, f"expected {strategy}")
    require(owner["status"]["observedGeneration"] == owner["metadata"]["generation"], "unobserved StatefulSet update")
    require(owner["status"]["readyReplicas"] == expected, f"expected {expected} Ready replicas")
    revision = owner["status"]["updateRevision"]
    items = [d for d in items if d["metadata"]["namespace"] == ns]
    members = [d for d in items if d["kind"] == "Pod" and any(
        ref.get("controller") and ref["uid"] == owner["metadata"]["uid"]
        for ref in d["metadata"].get("ownerReferences", []))]
    require(len(members) == count, f"expected {count} owned pods")
    require(len({p["metadata"]["uid"] for p in members}) == count, "duplicate pod UID")
    require(len({p["spec"]["nodeName"] for p in members}) == count, "pods must be on different nodes")
    ready = []
    for pod in members:
        meta, status = pod["metadata"], pod["status"]
        require(not meta.get("deletionTimestamp") and status["phase"] == "Running", "pod not running or terminating")
        require(meta["labels"]["controller-revision-hash"] == revision, "pod still on old revision")
        containers = status["containerStatuses"]
        require(len(containers) == 1 and containers[0]["name"] == "api" and containers[0]["started"]
                and "running" in containers[0]["state"], "API container has not started")
        conditions = [c["status"] for c in status["conditions"] if c["type"] == "Ready"]
        require(conditions in (["True"], ["False"]), "unknown pod readiness")
        if conditions == ["True"]:
            ready.append(meta["uid"])
    require(len(ready) == expected, f"expected {expected} Ready pods" if active_active else "expected one Ready pod")
    # A missing Service must not be mistaken for a successful empty check.
    required = {"api", "admin"}
    if any(p["name"] == "enroll" for p in spec["template"]["spec"]["containers"][0]["ports"]):
        required.add("enroll")
    services = {d["metadata"]["name"] for d in items if d["kind"] == "Service"
                and d["spec"].get("selector") == spec["selector"]["matchLabels"]}
    require({statefulset.removesuffix("-api") + "-" + suffix for suffix in required} <= services,
            "missing API Service or mismatched selector")
    for name in services:
        targets = set()
        for d in items:
            if d["kind"] != "EndpointSlice" or d["metadata"]["labels"].get("kubernetes.io/service-name") != name:
                continue
            for endpoint in d["endpoints"]:
                if endpoint.get("conditions", {}).get("ready") is not False:
                    targets.add(endpoint["targetRef"]["uid"])
        require(targets == set(ready), f"{name} must route exclusively to all Ready pods")
    if active_active:
        return tuple(sorted(ready))
    return ready[0], next(p["metadata"]["uid"] for p in members if p["metadata"]["uid"] != ready[0])


def check(snapshot, statefulset, previous=None):
    active, standby = inspect(snapshot, statefulset)
    if previous is not None:
        _, former_standby = inspect(previous, statefulset)
        require(active == former_standby, "previous standby did not take over")
    return active, standby


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("statefulset")
    parser.add_argument("snapshot", type=Path)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--previous", type=Path)
    mode.add_argument("--active-active", action="store_true")
    args = parser.parse_args()
    try:
        snapshot = json.loads(args.snapshot.read_text())
        if args.active_active:
            ready = inspect(snapshot, args.statefulset, active_active=True)
            print(f"API Services target all {len(ready)} Ready pods {', '.join(ready)}.")
            raise SystemExit(0)
        active, standby = check(snapshot, args.statefulset,
                                json.loads(args.previous.read_text()) if args.previous else None)
    except (KeyError, ValueError, TypeError, IndexError, OSError) as exc:
        parser.error(str(exc))
    print(f"Active pod UID {active}, standby pod UID {standby}. API Services target only the active pod.")

#!/usr/bin/env python3
"""Report the ImageStream tag annotation impact of ReleasePayload phase syncing.

The script is read-only. It applies the same phase-selection rules as the
release-controller to the current cluster state and reports which tags would be
updated if the controller were running with this change.

Usage:
  python3 hack/payload-phase-impact.py [--context app.ci]
  python3 hack/payload-phase-impact.py --namespace ocp --json
  python3 hack/payload-phase-impact.py --payloads-file payloads.json --imagestreams-file streams.json
"""

import argparse
from collections import Counter
from datetime import datetime, timezone
import json
from pathlib import Path
import subprocess
import sys
from typing import Any


PHASE_ANNOTATION = "release.openshift.io/phase"
SOURCE_ANNOTATION = "release.openshift.io/source"
REASON_ANNOTATION = "release.openshift.io/reason"
MESSAGE_ANNOTATION = "release.openshift.io/message"


def run_oc(context: str, resource: str, namespaces: list[str]) -> list[dict[str, Any]]:
    commands = []
    if namespaces:
        for namespace in namespaces:
            commands.append([
                "oc", f"--context={context}", "-n", namespace, "get", resource,
                "-o", "json", "--request-timeout=60s",
            ])
    else:
        commands.append([
            "oc", f"--context={context}", "get", resource, "--all-namespaces",
            "-o", "json", "--request-timeout=60s",
        ])

    items = []
    for command in commands:
        result = subprocess.run(command, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        if result.returncode:
            raise RuntimeError(f"oc failed ({result.returncode}): {result.stderr.strip()}")
        items.extend(json.loads(result.stdout).get("items", []))
    return items


def load_items(path: str) -> list[dict[str, Any]]:
    data = json.loads(Path(path).read_text())
    if isinstance(data, dict):
        return data.get("items", [])
    if isinstance(data, list):
        return data
    raise ValueError(f"{path} must contain a Kubernetes list or an array of objects")


def condition(payload: dict[str, Any], condition_type: str) -> dict[str, Any] | None:
    for item in payload.get("status", {}).get("conditions", []):
        if item.get("type") == condition_type:
            return item
    return None


def desired_phase(payload: dict[str, Any]) -> str | None:
    status = payload.get("status", {})
    if status.get("releaseCreationJobResult", {}).get("status") != "Success":
        return None
    failed = condition(payload, "PayloadFailed")
    if failed is not None and failed.get("status") == "True":
        return None
    accepted = condition(payload, "PayloadAccepted")
    if accepted is not None and accepted.get("status") == "True":
        return "Accepted"
    rejected = condition(payload, "PayloadRejected")
    if rejected is not None and rejected.get("status") == "True":
        return "Rejected"
    return None


def rejection_details(payload: dict[str, Any]) -> tuple[str, str]:
    rejected = condition(payload, "PayloadRejected")
    if rejected is not None and rejected.get("status") == "True":
        return rejected.get("reason", ""), rejected.get("message", "")
    return "VerificationFailed", "release verification failed"


def image_stream_tags(image_stream: dict[str, Any]) -> dict[str, dict[str, Any]]:
    return {tag.get("name", ""): tag for tag in image_stream.get("spec", {}).get("tags", [])}


def analyze(
    payloads: list[dict[str, Any]],
    image_streams: list[dict[str, Any]],
    sources: list[str],
) -> dict[str, Any]:
    streams = {
        (stream.get("metadata", {}).get("namespace"), stream.get("metadata", {}).get("name")): stream
        for stream in image_streams
    }
    source_filter = set(sources)
    counts = Counter()
    ignored_reasons = Counter()
    updates_by_namespace = Counter()
    current_phases = Counter()
    desired_phases = Counter()
    details = []

    for payload in payloads:
        metadata = payload.get("metadata", {})
        namespace = metadata.get("namespace", "")
        name = metadata.get("name", "")
        coordinates = payload.get("spec", {}).get("payloadCoordinates", {})
        result = {
            "payload": f"{namespace}/{name}",
            "coordinates": coordinates,
            "phase": desired_phase(payload),
        }
        counts["totalReleasePayloads"] += 1

        if result["phase"] is None:
            counts["nonTerminal"] += 1
            status = payload.get("status", {})
            creation_status = status.get("releaseCreationJobResult", {}).get("status") or "<unset>"
            failed = condition(payload, "PayloadFailed")
            if creation_status != "Success":
                ignored_reasons[f"releaseCreationJobResult={creation_status}"] += 1
            elif failed is not None and failed.get("status") == "True":
                ignored_reasons["payloadFailed=True"] += 1
            else:
                ignored_reasons["noTerminalAcceptanceCondition"] += 1
            result["action"] = "ignored"
            result["ignoredBecause"] = (
                f"releaseCreationJobResult={creation_status}"
                if creation_status != "Success"
                else "payloadFailed=True"
                if failed is not None and failed.get("status") == "True"
                else "noTerminalAcceptanceCondition"
            )
            details.append(result)
            continue

        desired_phases[result["phase"]] += 1
        stream_namespace = coordinates.get("namespace")
        stream_name = coordinates.get("imagestreamName")
        tag_name = coordinates.get("imagestreamTagName")
        if not stream_namespace or not stream_name or not tag_name:
            counts["incompleteCoordinates"] += 1
            result["action"] = "incomplete-coordinates"
            details.append(result)
            continue

        result["imageStreamTag"] = f"{stream_namespace}/{stream_name}:{tag_name}"
        image_stream = streams.get((stream_namespace, stream_name))
        if image_stream is None:
            counts["missingImageStream"] += 1
            result["action"] = "missing-imagestream"
            details.append(result)
            continue

        tag = image_stream_tags(image_stream).get(tag_name)
        if tag is None:
            counts["missingTag"] += 1
            result["action"] = "missing-tag"
            details.append(result)
            continue

        annotations = tag.get("annotations") or {}
        result["currentPhase"] = annotations.get(PHASE_ANNOTATION, "")
        result["source"] = annotations.get(SOURCE_ANNOTATION, "")
        current_phases[result["currentPhase"] or "<unset>"] += 1

        if source_filter:
            source_name = result["source"].split("/", 1)[-1] if "/" in result["source"] else ""
            if not source_name or source_name not in source_filter:
                counts["excludedBySourceFilter"] += 1
                result["action"] = "excluded-by-source-filter"
                details.append(result)
                continue

        result["desiredPhase"] = result["phase"]
        if result["phase"] == "Rejected":
            reason, message = rejection_details(payload)
            result["currentReason"] = annotations.get(REASON_ANNOTATION, "")
            result["currentMessage"] = annotations.get(MESSAGE_ANNOTATION, "")
            result["desiredReason"] = reason
            result["desiredMessage"] = message
            needs_update = (
                result["currentPhase"] != result["desiredPhase"]
                or result["currentReason"] != reason
                or result["currentMessage"] != message
            )
        else:
            result["currentReason"] = annotations.get(REASON_ANNOTATION, "")
            result["currentMessage"] = annotations.get(MESSAGE_ANNOTATION, "")
            result["desiredReason"] = ""
            result["desiredMessage"] = ""
            needs_update = (
                result["currentPhase"] != result["desiredPhase"]
                or bool(result["currentReason"])
                or bool(result["currentMessage"])
            )

        if needs_update:
            counts["wouldUpdate"] += 1
            updates_by_namespace[namespace] += 1
            result["action"] = "update"
        else:
            counts["alreadyCurrent"] += 1
            result["action"] = "already-current"
        details.append(result)

    return {
        "counts": dict(sorted(counts.items())),
        "nonTerminalByReason": dict(sorted(ignored_reasons.items())),
        "updatesByNamespace": dict(sorted(updates_by_namespace.items())),
        "currentPhases": dict(sorted(current_phases.items())),
        "desiredPhases": dict(sorted(desired_phases.items())),
        "details": details,
    }


def print_table(result: dict[str, Any], limit: int) -> None:
    counts = result["counts"]
    print("ReleasePayload phase annotation impact")
    print("=" * 80)
    print(f"Total ReleasePayloads:       {counts.get('totalReleasePayloads', 0)}")
    print(f"Non-terminal/ignored:       {counts.get('nonTerminal', 0)}")
    print(f"Would update tags:          {counts.get('wouldUpdate', 0)}")
    print(f"Already current:            {counts.get('alreadyCurrent', 0)}")
    print(f"Missing ImageStreams:       {counts.get('missingImageStream', 0)}")
    print(f"Missing tags:               {counts.get('missingTag', 0)}")
    print(f"Incomplete coordinates:     {counts.get('incompleteCoordinates', 0)}")
    print(f"Excluded by source filter:  {counts.get('excludedBySourceFilter', 0)}")
    print()
    print("Non-terminal reasons:", json.dumps(result["nonTerminalByReason"], sort_keys=True))
    print("Current phases:", json.dumps(result["currentPhases"], sort_keys=True))
    print("Desired phases:", json.dumps(result["desiredPhases"], sort_keys=True))
    print()

    updates = [item for item in result["details"] if item.get("action") == "update"]
    updates.sort(key=lambda item: (item.get("payload", ""), item.get("imageStreamTag", "")))
    if not updates:
        print("No ImageStream tag annotations would change.")
        return

    print("Planned changes (phase and diagnostic annotations):")
    print("-" * 80)
    visible_updates = updates if limit == 0 else updates[:limit]
    for item in visible_updates:
        current = item.get("currentPhase") or "<unset>"
        desired = item["desiredPhase"]
        print(f"{item.get('imageStreamTag', '<unknown>')}: {current} -> {desired}")
        if item.get("currentReason") != item.get("desiredReason"):
            print(f"  reason: {item.get('currentReason', '')!r} -> {item.get('desiredReason', '')!r}")
        if item.get("currentMessage") != item.get("desiredMessage"):
            print(f"  message: {item.get('currentMessage', '')!r} -> {item.get('desiredMessage', '')!r}")
    if limit and len(updates) > limit:
        print(f"... {len(updates) - limit} additional changes not shown")
    else:
        print(f"Total planned changes: {len(updates)}")


def main() -> int:
    parser = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument("--context", default="app.ci", help="oc context (default: app.ci)")
    parser.add_argument("--namespace", action="append", default=[], help="namespace to inspect; repeat as needed (default: all)")
    parser.add_argument("--source", action="append", default=[], help="model --limit-sources; repeat as needed (default: unrestricted)")
    parser.add_argument("--payloads-file", help="offline Kubernetes ReleasePayload list JSON")
    parser.add_argument("--imagestreams-file", help="offline Kubernetes ImageStream list JSON")
    parser.add_argument("--limit", type=int, default=50, help="changes to display, or 0 for all (default: 50)")
    parser.add_argument("--json", action="store_true", help="emit full JSON report")
    args = parser.parse_args()
    if args.limit < 0:
        parser.error("--limit must be zero or positive")
    if bool(args.payloads_file) != bool(args.imagestreams_file):
        parser.error("--payloads-file and --imagestreams-file must be provided together")

    if args.payloads_file and args.imagestreams_file:
        payloads = load_items(args.payloads_file)
        image_streams = load_items(args.imagestreams_file)
    else:
        payloads = run_oc(args.context, "releasepayloads.release.openshift.io", args.namespace)
        stream_namespaces = sorted({
            payload.get("spec", {}).get("payloadCoordinates", {}).get("namespace")
            for payload in payloads
            if payload.get("spec", {}).get("payloadCoordinates", {}).get("namespace")
        })
        image_streams = run_oc(args.context, "imagestreams.image.openshift.io", stream_namespaces)

    result = analyze(payloads, image_streams, args.source)
    if args.json:
        output = {
            "queriedAtUTC": datetime.now(timezone.utc).isoformat(),
            "context": None if args.payloads_file else args.context,
            "namespaces": args.namespace or ["<all>"],
            "sourceFilter": args.source or ["<unrestricted>"],
            **result,
        }
        print(json.dumps(output, indent=2))
    else:
        print_table(result, args.limit)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, RuntimeError, ValueError, json.JSONDecodeError) as error:
        print(f"error: {error}", file=sys.stderr)
        sys.exit(1)

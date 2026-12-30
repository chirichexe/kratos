#!/usr/bin/env python3
"""Parse Nsight Compute Roofline metrics into a KRATOS workload profile."""

from __future__ import annotations

import argparse
import csv
import json
import re
from pathlib import Path
from typing import Any

BOUND_COMPUTE = "compute-bound"
BOUND_MEMORY = "memory-bound"
BOUND_MIXED = "mixed"
BOUND_UNKNOWN = "unknown"

# Metrics that may be exposed by Nsight Compute.
METRIC_ALIASES = {
    "smThroughput": {
        "sm__throughput.avg.pct_of_peak_sustained_elapsed",
        "sm throughput",
        "sm throughput %",
        "smthroughput",
    },
    "dramThroughput": {
        "dram__throughput.avg.pct_of_peak_sustained_elapsed",
        "dram throughput",
        "dram throughput %",
        "dramthroughput",
    },
    "l2Throughput": {
        "lts__throughput.avg.pct_of_peak_sustained_elapsed",
        "l2 throughput",
        "l2 throughput %",
        "l2throughput",
    },
    "memoryStallPct": {
        "smsp__warp_issue_stalled_long_scoreboard_per_warp_active.pct",
        "memory stall %",
        "memory stall pct",
        "memorystallpct",
    },
    "achievedOccupancy": {
        "sm__warps_active.avg.pct_of_peak_sustained_active",
        "achieved occupancy",
        "achievedoccupancy",
    },
}

ALIAS_TO_METRIC = {
    alias.lower(): metric
    for metric, aliases in METRIC_ALIASES.items()
    for alias in aliases
}

# Roofline-derived metrics. Nsight metric names and availability can vary
# by GPU architecture and Nsight Compute version.
ROOFLINE_ALIASES = {
    "arithmeticIntensity": {
        "arithmetic intensity",
        "arithmetic intensity flop/byte",
        "ai",
    },
    "achievedFlops": {
        "achieved flops",
        "achieved performance",
        "flops",
        "floating point operations per second",
    },
    "dramBytes": {
        "dram bytes",
        "dram bytes transferred",
        "dram traffic",
        "memory traffic bytes",
    },
}


def normalize_name(name: str) -> str:
    return re.sub(r"\s+", " ", name.strip().lower())


def parse_number(value: Any) -> float | None:
    if isinstance(value, bool):
        return None

    if isinstance(value, (int, float)):
        return float(value)

    text = str(value).strip().replace(",", "")

    match = re.search(r"[-+]?\d+(?:\.\d+)?(?:[eE][-+]?\d+)?", text)

    if not match:
        return None

    try:
        return float(match.group(0))
    except ValueError:
        return None


def canonical_name(name: str) -> str | None:
    normalized = normalize_name(name)

    if normalized in ALIAS_TO_METRIC:
        return ALIAS_TO_METRIC[normalized]

    for metric, aliases in ROOFLINE_ALIASES.items():
        if normalized in aliases:
            return metric

    return None


def parse_text_metrics(text: str) -> dict[str, float]:
    metrics: dict[str, float] = {}

    for line in text.splitlines():
        parts = line.strip().split()

        if len(parts) < 2:
            continue

        name = canonical_name(parts[0])

        if name is None:
            continue

        value = parse_number(" ".join(parts[1:]))

        if value is not None:
            metrics.setdefault(name, value)

    return metrics


def parse_csv_metrics(text: str) -> dict[str, float]:
    metrics: dict[str, float] = {}

    try:
        rows = list(csv.reader(text.splitlines()))
    except csv.Error:
        return metrics

    for row in rows:
        if len(row) < 2:
            continue

        name = canonical_name(row[0])

        if name is None:
            continue

        value = parse_number(row[-1])

        if value is not None:
            metrics.setdefault(name, value)

    return metrics


def walk_json(value: Any) -> list[tuple[str, Any]]:
    pairs: list[tuple[str, Any]] = []

    if isinstance(value, dict):
        name = value.get("metric") or value.get("metricName") or value.get("name")
        metric_value = (
            value.get("value")
            or value.get("metricValue")
            or value.get("avg")
        )

        if name is not None and metric_value is not None:
            pairs.append((str(name), metric_value))

        for key, child in value.items():
            if isinstance(child, (dict, list)):
                pairs.extend(walk_json(child))
            else:
                pairs.append((str(key), child))

    elif isinstance(value, list):
        for child in value:
            pairs.extend(walk_json(child))

    return pairs


def parse_json_metrics(text: str) -> dict[str, float]:
    metrics: dict[str, float] = {}

    try:
        document = json.loads(text)
    except json.JSONDecodeError:
        return metrics

    for name, value in walk_json(document):
        canonical = canonical_name(name)

        if canonical is None:
            continue

        parsed = parse_number(value)

        if parsed is not None:
            metrics.setdefault(canonical, parsed)

    return metrics


def parse_file(path: Path) -> dict[str, float]:
    text = path.read_text(encoding="utf-8", errors="replace")

    metrics = parse_json_metrics(text)

    if not metrics:
        metrics = parse_csv_metrics(text)

    if not metrics:
        metrics = parse_text_metrics(text)

    return metrics


def classify_roofline(
    arithmetic_intensity: float,
    peak_flops: float,
    peak_bandwidth: float,
) -> str:
    """
    Classify workload using the Roofline ridge point.

    AI = FLOPs / bytes
    Ridge = peak FLOPs / peak bandwidth

    AI > Ridge: compute-bound region
    AI < Ridge: memory-bound region
    """

    if arithmetic_intensity <= 0 or peak_flops <= 0 or peak_bandwidth <= 0:
        return BOUND_UNKNOWN

    ridge_point = peak_flops / peak_bandwidth

    if arithmetic_intensity > ridge_point:
        return BOUND_COMPUTE

    if arithmetic_intensity < ridge_point:
        return BOUND_MEMORY

    return BOUND_MIXED


def classify(metrics: dict[str, float], peak_flops: float, peak_bandwidth: float) -> str:
    arithmetic_intensity = metrics.get("arithmeticIntensity")

    if arithmetic_intensity is not None:
        return classify_roofline(
            arithmetic_intensity,
            peak_flops,
            peak_bandwidth,
        )

    sm = metrics.get("smThroughput")
    dram = metrics.get("dramThroughput")
    l2 = metrics.get("l2Throughput")
    memory_stall = metrics.get("memoryStallPct")

    if sm is None and dram is None and l2 is None and memory_stall is None:
        return BOUND_UNKNOWN

    memory_values = [value for value in (dram, l2) if value is not None]
    memory_peak = max(memory_values) if memory_values else None

    compute_pressure = sm is not None and sm >= 70.0
    throughput_pressure = memory_peak is not None and memory_peak >= 70.0
    stall_pressure = memory_stall is not None and memory_stall >= 30.0

    memory_pressure = throughput_pressure or stall_pressure

    if compute_pressure and memory_pressure:
        return BOUND_MIXED

    if memory_pressure:
        return BOUND_MEMORY

    if compute_pressure:
        return BOUND_COMPUTE

    return BOUND_UNKNOWN


def write_summary(summary: dict[str, Any], path: Path) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)

    path.write_text(
        json.dumps(summary, indent=2, sort_keys=True) + "\n",
        encoding="utf-8",
    )


def main() -> int:
    parser = argparse.ArgumentParser(
        description="Parse Nsight Compute profiling metrics into a KRATOS profile"
    )

    parser.add_argument("--input", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)

    parser.add_argument(
        "--peak-flops",
        type=float,
        default=0,
        help="Peak GPU FLOPS in FLOP/s for the selected precision",
    )

    parser.add_argument(
        "--peak-bandwidth",
        type=float,
        default=0,
        help="Peak GPU DRAM bandwidth in bytes/s",
    )

    args = parser.parse_args()

    metrics = parse_file(args.input)

    bound_type = classify(
        metrics,
        args.peak_flops,
        args.peak_bandwidth,
    )

    summary = {
        "boundType": bound_type,
        "metrics": metrics,
    }

    write_summary(summary, args.output)

    print(json.dumps(summary, indent=2))

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
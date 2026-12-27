#!/usr/bin/env python3
"""Summary statistics and group aggregation for the upload benchmark."""

import statistics

from benchmark_upload_core import LABELS, NESTED_PHASES, PHASES, R2_STATES

def fmt(value, digits=3):
    return "n/a" if value is None else f"{value:.{digits}f}"


def percentile(values, fraction):
    if not values:
        return None
    ordered = sorted(values)
    position = max(0, min(len(ordered) - 1, int(round(fraction * (len(ordered) - 1)))))
    return ordered[position]


def metric_stats(values):
    if not values:
        return {"count": 0, "mean": None, "median": None, "p95": None, "min": None, "max": None}
    return {
        "count": len(values),
        "mean": round(statistics.fmean(values), 3),
        "median": round(statistics.median(values), 3),
        "p95": round(percentile(values, 0.95), 3),
        "min": round(min(values), 3),
        "max": round(max(values), 3),
    }


def phase_metrics(records):
    metrics = {}
    for phase in PHASES:
        metrics[phase + "_ms"] = metric_stats(
            [record[phase + "_ms"] for record in records if record.get(phase + "_ms") is not None]
        )
    for name in ("add", "commit", "total"):
        metrics[name + "_ms"] = metric_stats(
            [record[name + "_ms"] for record in records if record.get(name + "_ms") is not None]
        )
    return metrics


def summarise(records, expected, aborted_at):
    ok = [record for record in records if record["ok"]]
    total_ms = [record["total_ms"] for record in ok if record["total_ms"] is not None]
    bytes_total = sum(record["size_bytes"] for record in ok)
    complete = len(ok) == expected and len(records) == expected and aborted_at is None
    phases_measured = sum(1 for record in ok if record["phases_available"])
    return {
        "expected_images": expected,
        "attempted": len(records),
        "succeeded": len(ok),
        "failed": len(records) - len(ok),
        "complete": complete,
        "aborted_at": aborted_at,
        "total_bytes": bytes_total,
        "phases_available": bool(ok) and phases_measured == len(ok),
        "phases_measured_images": phases_measured,
        "metrics": phase_metrics(ok),
        "throughput_mb_s": round(bytes_total / 1e6 / (sum(total_ms) / 1000.0), 6)
        if total_ms and sum(total_ms) > 0
        else None,
    }


def empty_metrics():
    return {
        name + "_ms": metric_stats([])
        for name in (*PHASES, "add", "commit", "total")
    }


def phase_shares(records):
    shares = {}
    for phase in PHASES:
        ratios = [
            100.0 * record[phase + "_ms"] / record["total_ms"]
            for record in records
            if record.get(phase + "_ms") is not None
            and record.get("total_ms")
        ]
        shares[phase] = metric_stats(ratios)
    return shares


def aggregate_cells(cells, repetitions):
    groups = {}
    for label in LABELS:
        for r2 in R2_STATES:
            selected = [cell for cell in cells if cell["metadata"]["label"] == label and cell["metadata"]["r2"] == r2]
            selected.sort(key=lambda cell: cell["metadata"]["rep"])
            complete = [cell for cell in selected if cell["summary"]["complete"]]
            by_rep = {cell["metadata"]["rep"]: cell for cell in selected}
            rep_medians = []
            for rep in range(1, repetitions + 1):
                cell = by_rep.get(rep)
                if cell is None or cell["summary"].get("setup_error"):
                    rep_medians.append(None)
                else:
                    rep_medians.append(cell["summary"]["metrics"]["total_ms"]["median"])
            all_complete = len(complete) == repetitions
            records = (
                [
                    record
                    for cell in complete
                    for record in cell["records"]
                    if record["ok"]
                ]
                if all_complete
                else []
            )
            metrics = phase_metrics(records) if records else empty_metrics()
            total_ns = (
                sum(record["total_ns"] for record in records)
                if records and all(record.get("total_ns") is not None for record in records)
                else None
            )
            total_bytes = sum(record["size_bytes"] for record in records) if records else None
            reasons = {}
            for record in records:
                for phase, reason in record.get("phase_unavailable", {}).items():
                    reasons.setdefault(phase, {}).setdefault(reason, 0)
                    reasons[phase][reason] += 1
            groups[f"{label}-r2{r2}"] = {
                "label": label,
                "r2": r2,
                "repetitions_expected": repetitions,
                "repetitions_complete": len(complete),
                "complete": all_complete,
                "phases_available": bool(records)
                and all(record["phases_available"] for record in records),
                "rep_medians_total_ms": rep_medians,
                "pooled_total_ms": metrics["total_ms"],
                "total_ms": None if total_ns is None else round(total_ns / 1e6, 3),
                "total_bytes": total_bytes,
                "throughput_mb_s": (
                    round(total_bytes * 1000 / total_ns, 6) if total_ns else None
                ),
                "pooled_add_ms": metrics["add_ms"],
                "pooled_commit_ms": metrics["commit_ms"],
                "phase_stats": metrics,
                "phase_shares_pct": phase_shares(records) if records else {
                    phase: metric_stats([]) for phase in PHASES
                },
                "phase_parent": NESTED_PHASES,
                "phase_unavailable": reasons,
                "cells": [
                    {
                        "rep": cell["metadata"]["rep"],
                        "branch": cell["metadata"]["branch"],
                        "namespace": cell["metadata"]["namespace"],
                        "complete": cell["summary"]["complete"],
                        "phases_available": cell["summary"].get("phases_available", False),
                        "succeeded": cell["summary"]["succeeded"],
                        "failed": cell["summary"]["failed"],
                        "aborted_at": cell["summary"]["aborted_at"],
                        "total_ms": cell["summary"]["metrics"]["total_ms"],
                    }
                    for cell in selected
                ],
            }
    return groups


def compare_groups(groups):
    def mean(key):
        group = groups[key]
        return group["pooled_total_ms"]["mean"] if group["complete"] else None

    def delta(first, second):
        return None if first is None or second is None else round(first - second, 3)

    comparisons = {}
    for label in LABELS:
        comparisons[f"{label}_r2_overhead_ms_per_image"] = delta(
            mean(f"{label}-r2on"), mean(f"{label}-r2off")
        )
    for state in R2_STATES:
        old = mean(f"old-r2{state}")
        new = mean(f"new-r2{state}")
        improvement = delta(old, new)
        comparisons[f"uuid_r2{state}_improvement_ms_per_image"] = improvement
        comparisons[f"uuid_r2{state}_improvement_pct"] = (
            None if improvement is None or not old else round(100 * improvement / old, 3)
        )
    return comparisons

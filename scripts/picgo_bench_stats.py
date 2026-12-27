#!/usr/bin/env python3
"""Percentile and mock-request aggregation helpers for the PicGo benchmark."""

from __future__ import annotations

import statistics


def percentile(values: list[float], fraction: float) -> float | None:
    """Linear interpolation between closest ranks: position = (n - 1) * p."""
    ordered = sorted(values)
    if not ordered:
        return None
    if len(ordered) == 1:
        return ordered[0]
    position = max(0.0, min(1.0, fraction)) * (len(ordered) - 1)
    lower = int(position)
    upper = min(lower + 1, len(ordered) - 1)
    weight = position - lower
    return ordered[lower] * (1.0 - weight) + ordered[upper] * weight


def summarize(values: list[float]) -> dict:
    if not values:
        return {"n": 0, "min_ms": None, "p50_ms": None, "p90_ms": None,
                "p95_ms": None, "max_ms": None, "mean_ms": None}
    return {
        "n": len(values),
        "min_ms": round(min(values), 3),
        "p50_ms": round(percentile(values, 0.50), 3),
        "p90_ms": round(percentile(values, 0.90), 3),
        "p95_ms": round(percentile(values, 0.95), 3),
        "max_ms": round(max(values), 3),
        "mean_ms": round(statistics.fmean(values), 3),
    }


def _compact_summary(values: list[float]) -> dict:
    summary = summarize(values)
    return {
        "n": summary["n"],
        "min": summary["min_ms"],
        "p50": summary["p50_ms"],
        "p90": summary["p90_ms"],
        "p95": summary["p95_ms"],
        "max": summary["max_ms"],
        "mean": summary["mean_ms"],
    }


def mock_summary(samples: list[dict]) -> dict:
    """Summarise per-request mock counters over all timed samples."""
    if not samples:
        return {}

    def values_for(getter):
        result = []
        for sample in samples:
            value = getter(sample.get("mock", {}))
            if value is not None:
                result.append(float(value))
        return result

    request_values = values_for(lambda mock: mock.get("requests"))
    byte_values = values_for(
        lambda mock: mock.get("github_contents_bytes_in", 0)
        + mock.get("github_blob_bytes_in", 0)
        + mock.get("s3_put_bytes", 0)
    )
    inflight_values = values_for(lambda mock: mock.get("max_inflight"))
    kinds: dict[str, list[float]] = {}
    for sample in samples:
        for kind, count in sample.get("mock", {}).get("by_kind", {}).items():
            kinds.setdefault(kind, []).append(float(count))
    return {
        "requests": _compact_summary(request_values),
        "uploaded_bytes_in": _compact_summary(byte_values),
        "max_inflight": _compact_summary(inflight_values),
        "by_kind_median": {
            kind: round(percentile(counts, 0.50), 2)
            for kind, counts in sorted(kinds.items())
        },
    }

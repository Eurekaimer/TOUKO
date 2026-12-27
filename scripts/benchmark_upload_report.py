#!/usr/bin/env python3
"""CSV, JSON, Markdown and hash-microbenchmark writers for the upload benchmark."""

import csv
import json
import os
import statistics
from datetime import datetime, timezone

from benchmark_upload_core import FIELDS, LABELS, NESTED_PHASES, PHASES, R2_STATES
from benchmark_upload_stats import compare_groups, fmt
from benchmark_upload_support import command_env, die, run_checked, unique_base, write_json

def write_cell_outputs(base, metadata, summary, records):
    write_json(base + ".json", {"metadata": metadata, "summary": summary, "records": records})
    with open(base + ".csv", "w", newline="", encoding="utf-8") as handle:
        writer = csv.DictWriter(handle, fieldnames=FIELDS)
        writer.writeheader()
        for record in records:
            writer.writerow({field: record.get(field, "") for field in FIELDS})

    lines = [f"# Upload benchmark: {metadata['group']} / R2 {metadata['r2']} / rep {metadata['rep']}", ""]
    lines.append(f"- generated: {metadata['generated_at']}")
    lines.append(f"- repo: `{metadata['repo']}`")
    lines.append(f"- branch: `{metadata['branch']}`")
    lines.append(f"- namespace / R2 prefix: `{metadata['namespace']}` (`objects/{metadata['namespace']}/`)")
    lines.append(
        f"- R2 mode: `{metadata['r2'].get('mode', 'private')}`; "
        f"bucket: `{metadata['r2'].get('bucket')}`; public base: `{metadata['r2'].get('public_base_url')}`"
    )
    lines.append(f"- binary: `{metadata['binary']}` (sha256 `{metadata['binary_sha256']}`)")
    if metadata.get("source"):
        lines.append(f"- source: `{metadata['source']}` at `{metadata.get('source_head') or 'unknown'}`")
    lines.append(f"- runner: `{metadata['runner']}` (sha256 `{metadata['runner_sha256']}`)")
    lines.append(f"- images: {metadata['image_count']} ({metadata['total_bytes']} bytes)")
    corpus = metadata.get("corpus", {})
    if corpus.get("duplicate_groups"):
        pairs = "; ".join(
            f"{', '.join(group['files'])} (sha256 {group['sha256'][:12]}…)"
            for group in corpus["duplicate_groups"]
        )
        lines.append(f"- identical files kept in the corpus: {pairs}")
        lines.append(
            "- corpus caveat: old SHA-addressed paths can reuse one image blob for identical bytes; "
            "new UUID paths publish one image blob per asset. This cell's object work reflects its layout."
        )
    lines.append(
        "- timing: Go `time.Since` spans inside the staged add and published commit; setup and "
        "process start are outside the timed calls; measured operations are never retried"
    )
    lines.append(
        "- measured code: the runner compiled from an instrumented copy of the listed source; "
        "the supplied binary is used only for untimed setup"
    )
    lines.append(
        "- phases: exclusive buckets are ingest, metadata, install_rest, verify, save, git_prepare, "
        "upload, commit_git, r2, plan, journal, finalize, cleanup and other (CLI residual); "
        "decode, webp and hash are nested in ingest; verify_hash is nested in verify; "
        "upload_hash is nested in upload; total_hash sums image-byte hash writes and is "
        "nested/non-additive; r2_put/r2_ingest/r2_hash are nested in r2"
    )
    if not summary["phases_available"]:
        lines.append(
            "- **phase instrumentation unavailable**: per-phase values are omitted, not zero"
        )
    reasons = {}
    for record in records:
        for phase, reason in record.get("phase_unavailable", {}).items():
            reasons.setdefault(phase, set()).add(reason)
    if reasons:
        detail = "; ".join(
            f"{phase}: {' / '.join(sorted(values))}" for phase, values in sorted(reasons.items())
        )
        lines.append(f"- unavailable phases: {detail}")
    lines.append("")
    if summary["complete"]:
        lines.append(f"**Complete: {summary['succeeded']}/{summary['expected_images']} images.**")
    else:
        lines.append(
            f"**INCOMPLETE: {summary['succeeded']}/{summary['expected_images']} images succeeded, "
            f"{summary['failed']} failed, stopped at index {summary['aborted_at']}. "
            "Statistics below cover only the successful images and must not be compared with "
            "complete cells.**"
        )
    lines.append("")
    lines.append("| metric | count | mean ms | median ms | p95 ms | min ms | max ms |")
    lines.append("| --- | ---: | ---: | ---: | ---: | ---: | ---: |")
    for name in ("add_ms", "commit_ms", "total_ms"):
        stats = summary["metrics"][name]
        lines.append(
            f"| {name} | {stats['count']} | {fmt(stats['mean'])} | {fmt(stats['median'])} | "
            f"{fmt(stats['p95'])} | {fmt(stats['min'])} | {fmt(stats['max'])} |"
        )
    for phase in PHASES:
        stats = summary["metrics"][phase + "_ms"]
        parent = NESTED_PHASES.get(phase)
        label = f"{phase} (nested in {parent})" if parent else phase
        lines.append(
            f"| {label} | {stats['count']} | {fmt(stats['mean'])} | {fmt(stats['median'])} | "
            f"{fmt(stats['p95'])} | {fmt(stats['min'])} | {fmt(stats['max'])} |"
        )
    lines.append("")
    lines.append(f"- successful bytes: {summary['total_bytes']}")
    lines.append(f"- throughput (successful total): {fmt(summary['throughput_mb_s'])} MB/s")
    lines.append(f"- diagnostic wall time: {metadata['wall_seconds']} s")
    lines.append("")
    lines.append("Per-image records are in the adjacent `.json` and `.csv`; the `.jsonl` is the raw stream.")
    lines.append("")
    with open(base + ".md", "w", encoding="utf-8") as handle:
        handle.write("\n".join(lines))


def write_r2_inventory(out_dir, stamp, metadata, cells):
    observed = []
    violations = []
    for cell in cells:
        namespace = cell["metadata"].get("namespace")
        prefix = f"objects/{namespace}/"
        for record in cell["records"]:
            for item in record.get("r2_items") or []:
                path = item.get("object_path", "")
                if not path.startswith(prefix):
                    violations.append(
                        {
                            "cell": cell["metadata"]["group"],
                            "path": path,
                            "expected_prefix": prefix,
                        }
                    )
                observed.append(
                    {
                        "cell": cell["metadata"]["group"],
                        "namespace": namespace,
                        "index": record.get("index"),
                        "file": record.get("file"),
                        "object_path": path,
                        "action": item.get("action", ""),
                        "status": item.get("status", ""),
                        "error_code": item.get("error_code", ""),
                    }
                )
    unique_paths = sorted({item["object_path"] for item in observed if item["object_path"]})
    mode = metadata["r2"].get("mode")
    if mode == "published":
        cleanup_note = (
            "This is an evidence inventory, not deletion authorization. This run wrote to the "
            "configured production bucket after every input byte was verified from its public URL. "
            "Never delete the bucket. Remove only the exact object paths listed here after confirming "
            "ownership; do not list or delete by a generic prefix. R2 conditional DELETE cannot "
            "guarantee atomicity, and this harness never deletes objects."
        )
    else:
        cleanup_note = (
            "This is an evidence inventory, not deletion authorization. The bucket is expected to "
            "be temporary and private. Delete the whole bucket through the Cloudflare account API or "
            "dashboard after copying the results; do not delete keys by a generic prefix, and do not "
            "rely on conditional DELETE being enforced. This harness never deletes objects."
        )
    payload = {
        "mode": mode,
        "bucket": metadata["r2"]["bucket"],
        "endpoint": metadata["r2"]["endpoint"],
        "prefix": metadata["r2"]["prefix"],
        "observed_items": observed,
        "unique_object_paths": unique_paths,
        "prefix_violations": violations,
        "cleanup_note": cleanup_note,
    }
    base = unique_base(out_dir, f"upload-benchmark-{stamp}-r2-inventory")
    write_json(base + ".json", payload)
    lines = [
        "# R2 ownership inventory",
        "",
        f"- mode: `{payload['mode']}`",
        f"- bucket: `{payload['bucket']}`",
        f"- endpoint: `{payload['endpoint']}`",
        f"- prefix: `{payload['prefix']}`",
        f"- observed item rows: {len(observed)}",
        f"- unique object paths: {len(unique_paths)}",
        f"- prefix violations: {len(violations)}",
        "",
        payload["cleanup_note"],
        "",
    ]
    if unique_paths:
        lines.append("## Exact object paths observed")
        lines.append("")
        for path in unique_paths:
            lines.append(f"- `{path}`")
        lines.append("")
    with open(base + ".md", "w", encoding="utf-8") as handle:
        handle.write("\n".join(lines))
    return base, violations


def write_setup_failure(base, metadata, summary):
    write_json(base + ".json", {"metadata": metadata, "summary": summary, "records": []})
    lines = [
        f"# Upload benchmark: {metadata['group']} / R2 {metadata['r2']} / rep {metadata['rep']}",
        "",
        f"- generated: {metadata['generated_at']}",
        f"- repo: `{metadata['repo']}`",
        f"- branch: `{metadata['branch']}`",
        f"- namespace / R2 prefix: `{metadata['namespace']}`",
        f"- binary: `{metadata['binary']}`",
        "",
        "**SETUP FAILED; no timed image was measured. This cell must not be compared.**",
        "",
        f"- error: `{summary['setup_error']}`",
        "",
    ]
    with open(base + ".md", "w", encoding="utf-8") as handle:
        handle.write("\n".join(lines))


def write_group_csv(path, groups):
    fields = [
        "group",
        "label",
        "r2",
        "complete",
        "repetitions_complete",
        "phase",
        "parent",
        "count",
        "mean_ms",
        "median_ms",
        "p95_ms",
        "min_ms",
        "max_ms",
        "share_of_total_mean_pct",
        "share_of_total_median_pct",
    ]
    with open(path, "w", newline="", encoding="utf-8") as handle:
        writer = csv.DictWriter(handle, fieldnames=fields)
        writer.writeheader()
        for key in (f"{label}-r2{r2}" for label in LABELS for r2 in R2_STATES):
            group = groups[key]
            rows = [("total", None)]
            rows.extend((phase, NESTED_PHASES.get(phase)) for phase in PHASES)
            for phase, parent in rows:
                stats = group["phase_stats"][phase + "_ms"]
                share = group["phase_shares_pct"].get(
                    phase, {"mean": None, "median": None}
                )
                if phase == "total" and stats["mean"] is not None:
                    share = {"mean": 100.0, "median": 100.0}
                writer.writerow(
                    {
                        "group": key,
                        "label": group["label"],
                        "r2": group["r2"],
                        "complete": group["complete"],
                        "repetitions_complete": group["repetitions_complete"],
                        "phase": phase,
                        "parent": parent or "",
                        "count": stats["count"],
                        "mean_ms": "" if stats["mean"] is None else stats["mean"],
                        "median_ms": "" if stats["median"] is None else stats["median"],
                        "p95_ms": "" if stats["p95"] is None else stats["p95"],
                        "min_ms": "" if stats["min"] is None else stats["min"],
                        "max_ms": "" if stats["max"] is None else stats["max"],
                        "share_of_total_mean_pct": ""
                        if share.get("mean") is None
                        else round(share["mean"], 3),
                        "share_of_total_median_pct": ""
                        if share.get("median") is None
                        else round(share["median"], 3),
                    }
                )


def write_matrix_outputs(out_dir, stamp, metadata, cells, groups):
    base = unique_base(out_dir, f"upload-benchmark-{stamp}")
    comparisons = compare_groups(groups)
    payload = {
        "benchmark": metadata,
        "groups": groups,
        "comparisons": comparisons,
        "cells": [
            {
                "metadata": cell["metadata"],
                "summary": cell["summary"],
                "records_file": cell["metadata"].get("raw_jsonl"),
            }
            for cell in cells
        ],
    }
    write_json(base + ".json", payload)
    write_group_csv(base + "-groups.csv", groups)
    webp = metadata["webp"]
    lines = [
        f"# Upload benchmark matrix: {stamp}",
        "",
        f"- repo: `{metadata['repo']}`",
        f"- images: {metadata['image_count']} ({metadata['total_bytes']} bytes), expected {metadata['expected_images']}",
        f"- identical files: {metadata['corpus']['duplicate_file_count']} duplicate(s) in "
        f"{len(metadata['corpus']['duplicate_groups'])} group(s); the dataset was not changed",
        "- object-work caveat: old SHA-addressed paths can reuse one image blob for identical bytes; "
        "new asset-UUID paths publish one blob per asset, so the two builds do not perform identical work",
        f"- WebP conversion: {'enabled' if webp['convert'] else 'disabled'} for both builds"
        + ("" if webp["convert"] else " (`--webp=false`); the webp phase is therefore unavailable"),
        f"- repetitions per group: {metadata['repetitions']}",
        f"- R2 mode: `{metadata['r2']['mode']}`; endpoint/bucket: "
        f"`{metadata['r2']['endpoint']}` / `{metadata['r2']['bucket']}`",
        f"- R2 private-bucket confirmation: {metadata['r2']['private_bucket_confirmed']}; "
        f"public base: `{metadata['r2']['public_base_url']}`; "
        f"probe: `{json.dumps(metadata['r2']['probe'], ensure_ascii=False)}`",
        (
            f"- published proof: `{metadata['r2']['published_mapping']['proof']}` "
            f"(mapping sha256 `{metadata['r2']['published_mapping']['mapping_sha256']}`, "
            f"{metadata['r2']['published_mapping']['unique_contents']} unique contents, "
            f"{metadata['r2']['published_mapping']['unique_content_bytes']} bytes re-fetched and verified)"
            if metadata["r2"].get("published_mapping")
            else "- published proof: not used (private dedicated-bucket mode)"
        ),
        f"- binary revisions: "
        + ", ".join(
            f"{label}={entry['vcs_revision'] or 'unknown'}"
            for label, entry in metadata["binaries"].items()
        ),
        f"- R2 isolation: unique namespace per cell, objects under `objects/<namespace>/`; no deletes were issued",
        f"- R2 ownership inventory: `{metadata['r2']['inventory']}`; "
        + (
            "never delete the production bucket; remove only the exact listed object paths"
            if metadata["r2"]["mode"] == "published"
            else "delete the temporary bucket, not a generic prefix"
        )
        + ". R2 conditional DELETE cannot guarantee atomicity; this harness never deletes objects.",
        "- timing: Go `time.Since` spans inside the staged add and published commit; no measured retries",
        "- measured code: runners built from instrumented temporary copies of the listed sources; "
        "the supplied binaries are used only for untimed setup",
        "- phase buckets: ingest/metadata/install_rest/verify/save (add), "
        "git_prepare/upload/commit_git/plan/journal/finalize/r2/cleanup (commit), "
        "plus total and other (CLI residual). decode/webp/hash are nested in ingest; "
        "verify_hash is nested in verify; upload_hash is nested in upload; total_hash sums the "
        "image-byte hash writes and is nested/non-additive; r2_put/r2_ingest/r2_hash are nested in r2.",
        "- hash caveat: the hash aggregates count measured SHA-256 writes over image bytes only; "
        "sha256.New/Sum, metadata hashes and SDK signing are excluded.",
        "",
        "| group | R2 | complete reps | images | total ms | mean ms/image | median ms/image | p95 ms/image | MB/s |",
        "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
    ]
    for key in (f"{label}-r2{r2}" for label in LABELS for r2 in R2_STATES):
        group = groups[key]
        images = sum(cell["succeeded"] for cell in group["cells"])
        expected_images = metadata["expected_images"] * metadata["repetitions"]
        stats = group["pooled_total_ms"]
        lines.append(
            f"| {group['label']} | {group['r2']} | {group['repetitions_complete']}/{group['repetitions_expected']} | "
            f"{images}/{expected_images} | {fmt(group['total_ms'])} | {fmt(stats['mean'])} | "
            f"{fmt(stats['median'])} | {fmt(stats['p95'])} | {fmt(group['throughput_mb_s'])} |"
        )
    lines.append("")
    lines.append("## Comparisons")
    lines.append("")
    lines.append("Positive R2 overhead is slower; positive UUID improvement is faster.")
    lines.append("Values are differences in pooled mean milliseconds per image, not causal attribution.")
    lines.append("")
    for label in LABELS:
        key = f"{label}_r2_overhead_ms_per_image"
        lines.append(f"- {label} R2 overhead: {fmt(comparisons[key])} ms/image")
    for state in R2_STATES:
        key = f"uuid_r2{state}_improvement"
        lines.append(
            f"- UUID improvement with R2 {state}: {fmt(comparisons[key + '_ms_per_image'])} "
            f"ms/image ({fmt(comparisons[key + '_pct'])}%)"
        )
    lines.append("")
    lines.append("## Phase medians (ms, share of total in parentheses)")
    lines.append("")
    lines.append(
        "| phase | old / R2 off | old / R2 on | new / R2 off | new / R2 on |"
    )
    lines.append("| --- | ---: | ---: | ---: | ---: |")
    group_keys = [f"{label}-r2{r2}" for label in LABELS for r2 in R2_STATES]
    for phase in PHASES:
        cells_text = []
        for key in group_keys:
            group = groups[key]
            stats = group["phase_stats"][phase + "_ms"]
            share = group["phase_shares_pct"].get(phase, {})
            if not group["complete"] or stats["median"] is None:
                cells_text.append("n/a")
            elif share.get("median") is None:
                cells_text.append(fmt(stats["median"]))
            else:
                cells_text.append(f"{fmt(stats['median'])} ({fmt(share['median'], 1)}%)")
        label = f"{phase}*" if phase in NESTED_PHASES else phase
        lines.append(f"| {label} | " + " | ".join(cells_text) + " |")
    lines.append("")
    lines.append(
        "`*` nested phase: its share overlaps the parent phase and is not additive. "
        "The exclusive buckets plus `other` sum to the per-image total."
    )
    lines.append("")
    lines.append("## Unavailable phases")
    lines.append("")
    for key in group_keys:
        reasons = groups[key]["phase_unavailable"]
        if not reasons:
            continue
        detail = "; ".join(
            f"{phase}: {' / '.join(f'{reason} ({count})' for reason, count in sorted(values.items()))}"
            for phase, values in sorted(reasons.items())
        )
        lines.append(f"- **{key}**: {detail}")
    lines.append("")
    lines.append(f"- group CSV: `{base}-groups.csv` (one row per group and phase)")
    lines.append(
        "Only groups with every repetition complete are compared. An incomplete cell stops at its "
        "first failed add or commit, keeps partial raw data and is excluded from pooled statistics."
    )
    lines.append("")
    with open(base + ".md", "w", encoding="utf-8") as handle:
        handle.write("\n".join(lines))
    return base


def run_hash_bench(runner, runner_meta, images, out_dir, stamp, label, repeats, timeout):
    command = [runner, "-hash-dir", os.path.dirname(images[0]), "-hash-repeats", str(repeats)]
    proc = run_checked(command, command_env(), timeout, "SHA-256 microbenchmark")
    try:
        result = json.loads(proc.stdout)
    except json.JSONDecodeError as error:
        die(f"hash microbenchmark returned unreadable JSON: {error}")
    samples = result.get("samples", [])
    per_repeat = {}
    for sample in samples:
        repeat = sample.get("repeat")
        bucket = per_repeat.setdefault(
            repeat, {"repeat": repeat, "files": 0, "bytes": 0, "hash_ns": 0}
        )
        bucket["files"] += 1
        bucket["bytes"] += int(sample.get("size_bytes", 0))
        bucket["hash_ns"] += int(sample.get("hash_ns", 0))
    repeat_rows = []
    for repeat in sorted(per_repeat):
        bucket = per_repeat[repeat]
        seconds = bucket["hash_ns"] / 1e9
        bucket["hash_ms"] = round(bucket["hash_ns"] / 1e6, 3)
        bucket["mb_s"] = round(bucket["bytes"] / 1e6 / seconds, 3) if seconds > 0 else None
        repeat_rows.append(bucket)
    result["per_repeat"] = repeat_rows
    input_bytes = int(result.get("input_bytes_per_repeat", 0))
    if repeat_rows:
        pass_seconds = statistics.fmean(
            bucket["hash_ns"] / 1e9 for bucket in repeat_rows if bucket["hash_ns"] > 0
        )
        result["throughput_mb_s"] = (
            round(input_bytes / 1e6 / pass_seconds, 3) if pass_seconds > 0 else None
        )
    else:
        result["throughput_mb_s"] = None
    result["generated_at"] = datetime.now(timezone.utc).isoformat()
    result["label"] = label
    result["runner"] = runner_meta["runner"]
    result["runner_sha256"] = runner_meta.get("runner_sha256")
    result["source"] = runner_meta.get("source")
    result["source_head"] = runner_meta.get("source_head")
    result["phases"] = ["hash"]
    result["phase_note"] = (
        "the hash phase is measured per file for every repetition after one untimed warmup; "
        "it is not nested in any other measured phase"
    )
    base = unique_base(out_dir, f"hash-microbenchmark-{stamp}-{label}")
    write_json(base + ".json", result)
    fields = ["repeat", "file", "size_bytes", "hash_ns", "hash_ms"]
    with open(base + ".csv", "w", newline="", encoding="utf-8") as handle:
        writer = csv.DictWriter(handle, fieldnames=fields)
        writer.writeheader()
        for sample in samples:
            writer.writerow(
                {
                    "repeat": sample.get("repeat", ""),
                    "file": sample.get("file", ""),
                    "size_bytes": sample.get("size_bytes", ""),
                    "hash_ns": sample.get("hash_ns", ""),
                    "hash_ms": round(sample.get("hash_ns", 0) / 1e6, 6),
                }
            )
    lines = [
        f"# SHA-256 in-memory microbenchmark: {label}",
        "",
        f"{result.get('image_count', 0)} images, {input_bytes} bytes per pass, "
        f"{repeats} measured passes after one untimed warmup; Go `time.Since`.",
        "",
        "Each file is read outside the timer; only the in-memory `crypto/sha256` computation is timed. "
        "This excludes image processing, staging, GitHub and R2, and is **not** upload-stage timing. "
        "The hash phase is fully measured: "
        f"{len(samples)} per-file samples.",
        "",
        "| Metric | Value |",
        "| --- | ---: |",
        f"| Mean | {fmt(result.get('mean_ms'), 6)} ms/image |",
        f"| Median | {fmt(result.get('median_ms'), 6)} ms/image |",
        f"| P95 | {fmt(result.get('p95_ms'), 6)} ms/image |",
        f"| Throughput | {fmt(result.get('throughput_mb_s'))} MB/s |",
        "",
        "| pass | files | bytes | total ms | MB/s |",
        "| ---: | ---: | ---: | ---: | ---: |",
    ]
    for bucket in repeat_rows:
        lines.append(
            f"| {bucket['repeat']} | {bucket['files']} | {bucket['bytes']} | "
            f"{bucket['hash_ms']} | {fmt(bucket['mb_s'])} |"
        )
    lines.extend(
        [
            "",
            f"- runner: `{result['runner']}`",
            f"- source: `{result.get('source')}` at `{result.get('source_head')}`",
            "",
        ]
    )
    with open(base + ".md", "w", encoding="utf-8") as handle:
        handle.write("\n".join(lines))
    print(json.dumps({"hash_microbenchmark": base + ".json"}, ensure_ascii=False))
    return base

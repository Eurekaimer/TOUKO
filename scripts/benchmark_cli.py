#!/usr/bin/env python3
"""Manifest assembly and command-line flow for the local benchmark."""

from __future__ import annotations

import datetime
import json
import os
import shutil
import sys
import time

from benchmark_core import (
    HEIGHT,
    SCHEMA,
    SEED,
    WIDTH,
    BenchmarkError,
    binary_metadata,
    child_environment,
    environment_metadata,
    parse_arguments,
    prepare_binary,
    prepare_root,
    require,
)
from benchmark_fixtures import create_fixtures
from benchmark_measure import desktop_profiling_metadata, measure_scenario
from benchmark_state import prepare_baseline

def build_manifest(arguments, root, binary_info, fixtures, baselines, runs, measurements, started):
    prepared_only = bool(arguments.prepare_only)
    return {
        "schema": SCHEMA,
        "generated_at": datetime.datetime.now(datetime.timezone.utc).isoformat(
            timespec="seconds"
        ),
        "root": str(root),
        "prepared_only": prepared_only,
        "duration_seconds": time.perf_counter() - started,
        "parameters": {
            "counts": arguments.count_values,
            "repeat": arguments.repeat,
            "batch": arguments.batch,
            "fixture_seed": SEED,
            "fixture_width": WIDTH,
            "fixture_height": HEIGHT,
            "prepare_only": prepared_only,
        },
        "environment": environment_metadata(child_environment()),
        "binary": binary_info,
        "fixtures": {
            "generator": {
                "kind": "deterministic stdlib PNG",
                "seed": SEED,
                "width": WIDTH,
                "height": HEIGHT,
                "format": "8-bit RGB, filter 0, zlib level 6",
                "stability": (
                    "The same seed, dimensions and indices produce identical bytes; "
                    "sha256 is an aggregate over name, digest and size."
                ),
            },
            "datasets": {str(count): fixture for count, fixture in fixtures.items()},
        },
        "baselines": {
            str(count): baseline for count, baseline in baselines.items()
        },
        "runs": {
            str(count): runs.get(count, []) for count in arguments.count_values
        },
        "measurements": None
        if prepared_only
        else {str(count): scenario for count, scenario in measurements.items()},
        "desktop_profiling": desktop_profiling_metadata(root, baselines),
        "limitations": [
            "Timings use the host page cache; the benchmark does not drop caches.",
            "HTTP numbers cover loopback transfer and origin byte reads, not browser JavaScript, layout, paint or image decode.",
            "The repository is local Git; GitHub API and network publication latency are out of scope.",
            "Fixtures are synthetic deterministic PNGs, so results describe this corpus.",
            "Medians over --repeat samples are descriptive, not a confidence interval.",
            "Whole-tree RSS double-counts shared pages; renderer absence must not be reported as zero memory.",
            "Only this script's fresh root is writable; existing TOUKO galleries and states are never opened.",
        ],
    }


def write_manifest(path, manifest):
    temporary = path.with_name(path.name + ".tmp")
    with temporary.open("w", encoding="utf-8") as handle:
        json.dump(manifest, handle, indent=2)
        handle.write("\n")
    os.replace(temporary, path)


def print_summary(manifest, output, prepared_only):
    print(f"[result] Manifest: {output}", flush=True)
    for count, dataset in manifest["fixtures"]["datasets"].items():
        print(
            f"[result] fixtures assets={count}: images={dataset['images']['path']} "
            f"batch={dataset['batch']['path']}",
            flush=True,
        )
    if prepared_only:
        for count, baseline in manifest["baselines"].items():
            print(
                f"[result] assets={count}: state={baseline['state']} gallery={baseline['gallery']}",
                flush=True,
            )
        return
    for count, scenario in manifest["measurements"].items():
        parts = []
        for metric, data in scenario["metrics"].items():
            median = data["median_seconds"]
            parts.append(
                f"{metric}={median * 1000:.1f}ms" if median is not None else f"{metric}=n/a"
            )
        print(f"[result] assets={count}: " + " ".join(parts), flush=True)
    for count, baseline in manifest["baselines"].items():
        print(
            f"[result] desktop state assets={count}: {baseline['state']}",
            flush=True,
        )


def execute(arguments, root):
    started = time.perf_counter()
    environment = child_environment()
    require(shutil.which("git") is not None, "git is required on PATH")
    binary, build_seconds, built = prepare_binary(
        root, arguments.binary, environment
    )
    binary_info = binary_metadata(binary)
    binary_info.update({"built_by_benchmark": built, "build_seconds": build_seconds})
    print(f"[binary] {binary} sha256={binary_info['sha256']}", flush=True)

    fixtures = {}
    for count in arguments.count_values:
        fixtures[count] = create_fixtures(
            root, count, arguments.batch, SEED, WIDTH, HEIGHT
        )

    baselines = {}
    for count in arguments.count_values:
        baselines[count] = prepare_baseline(
            binary, root, count, fixtures[count], environment
        )

    measurements = {}
    runs = {}
    if not arguments.prepare_only:
        for count in arguments.count_values:
            print(f"[measure] assets={count}", flush=True)
            scenario, scenario_runs = measure_scenario(
                binary,
                root,
                count,
                fixtures[count],
                baselines[count],
                arguments.repeat,
                arguments.batch,
                environment,
            )
            measurements[count] = scenario
            runs[count] = scenario_runs

    manifest = build_manifest(
        arguments,
        root,
        binary_info,
        fixtures,
        baselines,
        runs,
        measurements,
        started,
    )
    output = root / "benchmark.json"
    write_manifest(output, manifest)
    print_summary(manifest, output, arguments.prepare_only)
    print(f"[result] Workspace retained at {root}", flush=True)
    return 0


def main(argv):
    root = None
    try:
        arguments = parse_arguments(argv)
        root = prepare_root(arguments.root)
        print(f"[workspace] {root}", flush=True)
        return execute(arguments, root)
    except KeyboardInterrupt:
        print("benchmark interrupted", file=sys.stderr)
        if root is not None:
            print(f"workspace retained at {root}", file=sys.stderr)
        return 130
    except BenchmarkError as error:
        print(f"benchmark failed: {error}", file=sys.stderr)
        if root is not None:
            print(f"workspace retained at {root}", file=sys.stderr)
        return 1
    except Exception as error:  # an unexpected bug must still name the retained root
        print(f"benchmark failed: {type(error).__name__}: {error}", file=sys.stderr)
        if root is not None:
            print(f"workspace retained at {root}", file=sys.stderr)
        return 1

#!/usr/bin/env python3
"""Scenario measurement and desktop profiling metadata for the local benchmark."""

from __future__ import annotations

import shlex
import time
from pathlib import Path

from benchmark_core import METRICS, STARTUP_TIMEOUT, require, sha256_bytes
from benchmark_server import (
    http_read,
    parse_json_body,
    read_server_startup,
    start_server,
    stop_server,
    stop_server_quietly,
    summarize_metric,
    validate_state,
)
from benchmark_state import (
    cli_call,
    cli_json,
    decode_json,
    gallery_head,
    prepare_mutation,
    prepare_read_state,
)

def measure_scenario(binary, root, count, fixture, baseline, repeat, batch, environment):
    scenarios = {metric: [] for metric in METRICS}
    runs = []
    batch_dir = Path(fixture["batch"]["path"])
    batch_paths = sorted(batch_dir.glob("*.png"))
    require(len(batch_paths) == batch, "batch fixture count changed")
    total_after_commit = count + batch
    find_counts = []
    reindex_counts = []
    staged_counts = []
    commit_change_counts = []
    commit_asset_counts = []
    sync_counts = []
    verify_assets = []
    verify_objects = []

    for repetition in range(1, repeat + 1):
        run_dir = root / "runs" / str(count) / f"rep-{repetition:02d}"
        read_state = prepare_read_state(
            binary, baseline, run_dir, count, environment, root
        )
        mutation_state, mutation_gallery, head_before = prepare_mutation(
            binary, baseline, run_dir, count, environment, root
        )
        run_info = {
            "repeat": repetition,
            "read_state": str(read_state),
            "mutation_gallery": str(mutation_gallery),
            "mutation_state": str(mutation_state),
            "head_before": head_before,
        }

        # Cold process startup, then warm HTTP state and original-byte loads on
        # the same process. The startup sample ends at a successful /api/state;
        # all semantic validation happens after the clock stops.
        started = time.perf_counter()
        server = start_server(binary, read_state, environment, root)
        server_ok = False
        try:
            url = read_server_startup(server, started + STARTUP_TIMEOUT, read_state)
            status, _, body = http_read(f"{url}/api/state")
            startup_seconds = time.perf_counter() - started
            require(status == 200, f"startup state returned HTTP {status}")
            startup_state = parse_json_body(f"{url}/api/state", body)
            validate_state(startup_state, count)
            scenarios["startup_state"].append(
                {"seconds": startup_seconds, "url": url, "assets": count}
            )

            state_started = time.perf_counter()
            status, _, body = http_read(f"{url}/api/state")
            state_seconds = time.perf_counter() - state_started
            require(status == 200, f"gallery state returned HTTP {status}")
            state_payload = parse_json_body(f"{url}/api/state", body)
            assets = validate_state(state_payload, count)
            scenarios["http_state"].append(
                {"seconds": state_seconds, "assets": count, "changes": 0}
            )

            if count:
                view = assets[(repetition - 1) % count]
                asset = view["asset"]
                image_url = f"{url}/api/assets/{asset['id']}/image"
                image_started = time.perf_counter()
                status, headers, data = http_read(image_url)
                image_seconds = time.perf_counter() - image_started
                require(status == 200, f"image load returned HTTP {status}")
                require(
                    headers.get("content-type", "").split(";")[0] == asset["object"]["mime"],
                    "image response Content-Type differs from the Asset",
                )
                require(
                    len(data) == asset["object"]["size"],
                    "image response size differs from the Asset",
                )
                digest = sha256_bytes(data)
                require(
                    digest == asset["object"]["hash"],
                    "full image bytes do not match the Asset content hash",
                )
                scenarios["image_bytes"].append(
                    {
                        "seconds": image_seconds,
                        "asset_id": asset["id"],
                        "bytes": len(data),
                        "sha256": digest,
                    }
                )
            server_ok = True
        finally:
            if server_ok:
                stop_server(server)
            else:
                stop_server_quietly(server)

        # Fresh CLI process per find and reindex sample.
        seconds, command, result = cli_call(
            binary, read_state, ["find", "bench"], environment, root
        )
        found = decode_json(command, result)
        found_assets = found.get("assets")
        require(isinstance(found_assets, list), "find did not return an asset list")
        require(
            len(found_assets) == count,
            f"find returned {len(found_assets)} assets, expected {count}",
        )
        require(
            all(view.get("state") == "committed" for view in found_assets),
            "find returned a non-committed Asset",
        )
        find_counts.append(len(found_assets))
        scenarios["find"].append(
            {"seconds": seconds, "query": "bench", "matches": len(found_assets)}
        )

        seconds, command, result = cli_call(
            binary, read_state, ["reindex"], environment, root
        )
        reindexed = decode_json(command, result)
        require(reindexed.get("head") == baseline["head"], "reindex head differs")
        require(
            reindexed.get("asset_count") == count,
            "reindex asset count differs",
        )
        after_reindex = cli_json(binary, read_state, ["status"], environment, root)
        require(after_reindex.get("changes") == [], "reindex changed staged state")
        reindex_counts.append(reindexed.get("asset_count"))
        scenarios["reindex"].append(
            {
                "seconds": seconds,
                "asset_count": reindexed.get("asset_count"),
                "head": reindexed.get("head"),
            }
        )

        # Each mutation starts from an independent clone of the same N baseline.
        seconds, command, result = cli_call(
            binary, mutation_state, ["add", *[str(path) for path in batch_paths]],
            environment, root,
        )
        added = decode_json(command, result)
        require(
            len(added.get("assets", [])) == batch,
            "batch add returned the wrong number of Assets",
        )
        head_after_add = gallery_head(mutation_gallery, environment)
        require(head_after_add == head_before, "batch add moved the published HEAD")
        staged = cli_json(binary, mutation_state, ["status"], environment, root)
        changes = staged.get("changes", [])
        require(len(changes) == batch, "batch add staged the wrong change count")
        require(all(change.get("kind") == "add" for change in changes), "batch add staged a non-add change")
        require(
            staged.get("head") == head_before and staged.get("base_head") == head_before,
            "batch add changed HEAD/base before commit",
        )
        staged_counts.append(len(changes))
        scenarios["batch_add"].append(
            {
                "seconds": seconds,
                "files": batch,
                "staged": len(changes),
                "head_unchanged": True,
            }
        )

        seconds, command, result = cli_call(
            binary,
            mutation_state,
            ["commit", "-m", f"benchmark: add {batch} assets at {count}"],
            environment,
            root,
        )
        committed = decode_json(command, result)
        require(committed.get("change_count") == batch, "commit change count differs")
        require(
            committed.get("asset_count") == total_after_commit,
            "commit asset count differs",
        )
        head_after = gallery_head(mutation_gallery, environment)
        require(committed.get("head") == head_after, "commit result head differs from Git")
        require(head_after != head_before, "commit did not move HEAD")
        after_commit = cli_json(binary, mutation_state, ["status"], environment, root)
        require(after_commit.get("changes") == [], "commit left staged changes")
        scenarios["commit"].append(
            {"seconds": seconds, "changes": batch, "assets": total_after_commit}
        )
        listed = cli_json(binary, mutation_state, ["ls"], environment, root)
        require(
            len(listed.get("assets", [])) == total_after_commit,
            "post-commit listing count differs",
        )

        verifier_state = run_dir / "verifier-state"
        cli_json(
            binary,
            verifier_state,
            ["repo", "use", "--local", str(mutation_gallery)],
            environment,
            root,
        )
        synced = cli_json(binary, verifier_state, ["sync"], environment, root)
        require(synced.get("head") == head_after, "fresh sync head differs after commit")
        require(
            synced.get("asset_count") == total_after_commit,
            "fresh sync asset count differs after commit",
        )
        verified = cli_json(binary, verifier_state, ["verify"], environment, root)
        require(verified.get("assets") == total_after_commit, "fresh verify asset count differs")
        require(verified.get("objects") == total_after_commit, "fresh verify object count differs")
        sync_counts.append(synced.get("asset_count"))
        verify_assets.append(verified.get("assets"))
        verify_objects.append(verified.get("objects"))
        commit_change_counts.append(committed.get("change_count"))
        commit_asset_counts.append(committed.get("asset_count"))

        run_info.update(
            {
                "verifier_state": str(verifier_state),
                "head_after": head_after,
                "staged": len(changes),
                "fresh_sync_assets": synced.get("asset_count"),
            }
        )
        runs.append(run_info)

    metrics = {}
    for metric in METRICS:
        skipped = None
        if metric == "image_bytes" and count == 0:
            skipped = "no committed Assets at cardinality 0"
        require(
            len(scenarios[metric]) == (0 if skipped else repeat),
            f"{metric} did not record every repetition",
        )
        metrics[metric] = summarize_metric(scenarios[metric], skipped)

    return (
        {
            "assets": count,
            "metrics": metrics,
            "medians_seconds": {
                metric: metrics[metric]["median_seconds"] for metric in METRICS
            },
            "checks": {
                "expected_assets": count,
                "expected_after_batch": total_after_commit,
                "fixture_assets": fixture["images"]["count"],
                "fixture_batch": fixture["batch"]["count"],
                "find_matches": find_counts,
                "reindex_asset_counts": reindex_counts,
                "batch_add_staged": staged_counts,
                "add_never_moved_head": True,
                "commit_change_counts": commit_change_counts,
                "commit_asset_counts": commit_asset_counts,
                "commit_cleared_changes": True,
                "fresh_sync_asset_counts": sync_counts,
                "fresh_verify_assets": verify_assets,
                "fresh_verify_objects": verify_objects,
                "image_hashes_verified": len(scenarios["image_bytes"]),
            },
        },
        runs,
    )


def desktop_profiling_metadata(root, baselines):
    """Exact roots and commands for the separate Linux RSS workflow."""
    desktop_binary = root / "bin" / "touko-desktop"
    build = shlex.join(
        [
            "go",
            "build",
            "-trimpath",
            "-buildvcs=false",
            "-o",
            str(desktop_binary),
            "./apps/desktop",
        ]
    )
    launches = {}
    profilers = {}
    for count, baseline in baselines.items():
        launches[str(count)] = shlex.join(
            [
                str(desktop_binary),
                "--state-dir",
                baseline["state"],
                "--port",
                "0",
            ]
        )
        profilers[str(count)] = {
            phase: shlex.join(
                [
                    "python3",
                    "scripts/desktop-memory.py",
                    "--pid",
                    "PID",
                    "--phase",
                    phase,
                    "--output",
                    str(root / "profiles" / f"{count}.jsonl"),
                    "--samples",
                    "5",
                    "--interval",
                    "0.2",
                ]
            )
            for phase in ("startup", "loaded", "browsed", "committed")
        }
    return {
        "build_desktop": build,
        "state_dirs": {
            str(count): baseline["state"] for count, baseline in baselines.items()
        },
        "launch": launches,
        "profiler_commands": profilers,
        "phases": ["startup", "loaded", "browsed", "committed"],
        "profiler_contract": "Appends one JSONL row per invocation; see scripts/desktop-memory.py.",
        "rss_caveat": (
            "Whole-tree RSS adds shared pages repeatedly; compare per-process values "
            "or use PSS/USS before treating a tree total as additional memory."
        ),
    }

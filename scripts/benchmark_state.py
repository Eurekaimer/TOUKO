#!/usr/bin/env python3
"""Local CLI, Git gallery and baseline state helpers for the local benchmark."""

from __future__ import annotations

import json
import shlex
import subprocess
import time

from benchmark_core import BASELINE_ADD_CHUNK, COMMAND_TIMEOUT, BenchmarkError, require

def cli_call(binary, state, arguments, environment, cwd):
    command = [
        str(binary),
        "--state-dir",
        str(state),
        *[str(argument) for argument in arguments],
        "--json",
    ]
    started = time.perf_counter()
    try:
        result = subprocess.run(
            command,
            cwd=str(cwd),
            env=environment,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=COMMAND_TIMEOUT,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        raise BenchmarkError(f"{shlex.join(command)}: {error}") from error
    return time.perf_counter() - started, command, result


def decode_json(command, result):
    stdout = result.stdout.decode("utf-8", "replace")
    stderr = result.stderr.decode("utf-8", "replace")
    if result.returncode != 0:
        raise BenchmarkError(
            f"{shlex.join(command)} exited {result.returncode}\n"
            f"stdout: {stdout.strip()}\nstderr: {stderr.strip()}"
        )
    try:
        return json.loads(stdout)
    except json.JSONDecodeError as error:
        raise BenchmarkError(
            f"{shlex.join(command)} did not emit JSON: {error}\nstdout: {stdout[:2000]}"
        ) from error


def cli_json(binary, state, arguments, environment, cwd):
    _, command, result = cli_call(binary, state, arguments, environment, cwd)
    return decode_json(command, result)


def run_git(arguments, environment, cwd):
    command = ["git", *[str(argument) for argument in arguments]]
    try:
        result = subprocess.run(
            command,
            cwd=str(cwd) if cwd else None,
            env=environment,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=COMMAND_TIMEOUT,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        raise BenchmarkError(f"{shlex.join(command)}: {error}") from error
    if result.returncode != 0:
        raise BenchmarkError(
            f"{shlex.join(command)} exited {result.returncode}: "
            f"{result.stderr.decode('utf-8', 'replace').strip()}"
        )
    return result.stdout.decode("utf-8", "replace").strip()


def gallery_head(gallery, environment):
    return run_git(
        ["--git-dir", str(gallery), "rev-parse", "refs/heads/main"], environment, None
    )


def clone_gallery(source, destination, environment):
    destination.parent.mkdir(parents=True, exist_ok=True)
    run_git(
        [
            "clone",
            "--bare",
            "--no-hardlinks",
            "--quiet",
            str(source),
            str(destination),
        ],
        environment,
        None,
    )


def add_baseline_images(binary, state, images, environment, cwd):
    paths = [str(path) for path in images]
    for start in range(0, len(paths), BASELINE_ADD_CHUNK):
        chunk = paths[start : start + BASELINE_ADD_CHUNK]
        added = cli_json(binary, state, ["add", "--hash", *chunk], environment, cwd)
        require(
            len(added.get("assets", [])) == len(chunk),
            f"baseline add returned {len(added.get('assets', []))} assets for {len(chunk)} files",
        )


def prepare_baseline(binary, root, count, fixture, environment):
    """Create the committed N-asset gallery and a read-only profiler state."""
    base = root / "datasets" / str(count)
    state = base / "state"
    gallery = base / "gallery.git"
    print(f"[baseline] initialize assets={count} under {base}", flush=True)

    initialized = cli_json(
        binary, state, ["repo", "init", "--local", str(gallery)], environment, root
    )
    require(
        initialized.get("asset_count") == 0,
        "baseline init reported nonzero assets",
    )
    initial_head = gallery_head(gallery, environment)
    require(initialized.get("head") == initial_head, "init head differs from Git")

    if count:
        image_paths = sorted((base / "images").glob("*.png"))
        require(len(image_paths) == count, "fixture image count changed before baseline setup")
        add_baseline_images(binary, state, image_paths, environment, root)
        staged = cli_json(binary, state, ["status"], environment, root)
        changes = staged.get("changes", [])
        require(
            len(changes) == count,
            f"baseline staged {len(changes)} changes, expected {count}",
        )
        require(
            staged.get("head") == initial_head and staged.get("base_head") == initial_head,
            "baseline add moved HEAD before commit",
        )
        committed = cli_json(
            binary,
            state,
            ["commit", "-m", f"benchmark: baseline {count} assets"],
            environment,
            root,
        )
        require(
            committed.get("change_count") == count,
            "baseline commit did not publish every staged asset",
        )
        require(committed.get("asset_count") == count, "baseline commit asset count differs")

    head = gallery_head(gallery, environment)
    require(head, "baseline gallery has no main commit")
    if count:
        require(head != initial_head, "baseline commit did not move HEAD")

    status = cli_json(binary, state, ["status"], environment, root)
    require(status.get("changes") == [], "baseline state is not clean")
    require(status.get("head") == head, "baseline state head differs from Git")

    verified = cli_json(binary, state, ["verify"], environment, root)
    require(verified.get("head") == head, "baseline verify head differs")
    require(verified.get("assets") == count, "baseline verify asset count differs")
    require(verified.get("objects") == count, "baseline verify object count differs")

    state_assets = cli_json(binary, state, ["ls"], environment, root).get("assets", [])
    require(len(state_assets) == count, "baseline state listing count differs")
    expected_ids = sorted(view["asset"]["id"] for view in state_assets)

    verify_state = base / "verify-state"
    cli_json(
        binary,
        verify_state,
        ["repo", "use", "--local", str(gallery)],
        environment,
        root,
    )
    synced = cli_json(binary, verify_state, ["sync"], environment, root)
    require(synced.get("head") == head, "fresh baseline sync head differs")
    require(synced.get("asset_count") == count, "fresh baseline sync asset count differs")
    recovered = cli_json(binary, verify_state, ["ls"], environment, root).get("assets", [])
    require(
        sorted(view["asset"]["id"] for view in recovered) == expected_ids,
        "fresh baseline sync recovered different Asset identities",
    )

    return {
        "state": str(state),
        "gallery": str(gallery),
        "verify_state": str(verify_state),
        "head": head,
        "assets": count,
        "objects": count,
        "fixture_images": fixture["images"]["path"],
        "fixture_batch": fixture["batch"]["path"],
    }


def prepare_read_state(binary, base, run_dir, expected, environment, root):
    state = run_dir / "read-state"
    cli_json(
        binary,
        state,
        ["repo", "use", "--local", base["gallery"]],
        environment,
        root,
    )
    synced = cli_json(binary, state, ["sync"], environment, root)
    require(synced.get("head") == base["head"], "read-state sync head differs")
    require(
        synced.get("asset_count") == expected,
        "read-state sync asset count differs",
    )
    return state


def prepare_mutation(binary, base, run_dir, expected, environment, root):
    gallery = run_dir / "gallery.git"
    clone_gallery(base["gallery"], gallery, environment)
    state = run_dir / "mutate-state"
    cli_json(
        binary,
        state,
        ["repo", "use", "--local", str(gallery)],
        environment,
        root,
    )
    synced = cli_json(binary, state, ["sync"], environment, root)
    require(synced.get("head") == base["head"], "mutation clone head differs")
    require(
        synced.get("asset_count") == expected,
        "mutation clone asset count differs",
    )
    head = gallery_head(gallery, environment)
    require(head == base["head"], "mutation gallery head differs from baseline")
    return state, gallery, head

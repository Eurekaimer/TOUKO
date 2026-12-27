#!/usr/bin/env python3
"""Core constants, subprocess helpers and setup for the local benchmark."""

from __future__ import annotations

import argparse
import hashlib
import os
import platform
import shlex
import shutil
import subprocess
import time
import urllib.request
import zlib
from pathlib import Path

SCHEMA = "touko-benchmark/v1"
PROJECT_ROOT = Path(__file__).resolve().parents[1]
DEFAULT_COUNTS = (0, 100, 1000)
DEFAULT_REPEAT = 3
DEFAULT_BATCH = 10
WIDTH = 256
HEIGHT = 192
SEED = 20261018
PNG_SIGNATURE = b"\x89PNG\r\n\x1a\n"
METRICS = (
    "startup_state",
    "http_state",
    "image_bytes",
    "find",
    "reindex",
    "batch_add",
    "commit",
)
CREDENTIAL_ENV = ("GITHUB_TOKEN", "GH_TOKEN", "TOUKO_HOME")
GIT_ISOLATION_ENV = (
    "GIT_DIR",
    "GIT_WORK_TREE",
    "GIT_INDEX_FILE",
    "GIT_OBJECT_DIRECTORY",
    "GIT_ALTERNATE_OBJECT_DIRECTORIES",
)
BASELINE_ADD_CHUNK = 100
STARTUP_TIMEOUT = 120.0
HTTP_TIMEOUT = 120.0
COMMAND_TIMEOUT = 1200.0
SHUTDOWN_TIMEOUT = 20.0
HTTP_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


class BenchmarkError(RuntimeError):
    """An observable benchmark invariant or subprocess/HTTP call failed."""


def require(condition, message):
    if not condition:
        raise BenchmarkError(message)


def sha256_bytes(data):
    return hashlib.sha256(data).hexdigest()


def sha256_file(path):
    digest = hashlib.sha256()
    with Path(path).open("rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def child_environment():
    """Return a child environment without credentials or an ambient TOUKO_HOME."""
    environment = {
        key: value
        for key, value in os.environ.items()
        if key not in CREDENTIAL_ENV and key not in GIT_ISOLATION_ENV
    }
    environment.update(
        {
            "GIT_TERMINAL_PROMPT": "0",
            # Keep builds offline and on the installed toolchain, like examples/demo.sh.
            "GOPROXY": "off",
            "GOSUMDB": "off",
            "GOTOOLCHAIN": "local",
            "GONOPROXY": "none",
            # Never route the benchmark's loopback HTTP through a proxy.
            "NO_PROXY": "127.0.0.1,localhost",
            "no_proxy": "127.0.0.1,localhost",
        }
    )
    return environment


def command_output(argv, environment, cwd=None):
    try:
        result = subprocess.run(
            [str(part) for part in argv],
            cwd=str(cwd) if cwd else None,
            env=environment,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=COMMAND_TIMEOUT,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        raise BenchmarkError(f"{shlex.join([str(part) for part in argv])}: {error}") from error
    if result.returncode != 0:
        raise BenchmarkError(
            f"{shlex.join([str(part) for part in argv])} exited {result.returncode}: "
            f"{result.stderr.decode('utf-8', 'replace').strip()}"
        )
    return result.stdout.decode("utf-8", "replace")


def optional_command_output(argv, environment, cwd=None):
    try:
        return command_output(argv, environment, cwd).strip()
    except BenchmarkError:
        return None


def first_line(text):
    if not text:
        return None
    return text.strip().splitlines()[0]


def cpu_model():
    try:
        for line in Path("/proc/cpuinfo").read_text(errors="replace").splitlines():
            if line.lower().startswith("model name"):
                return line.split(":", 1)[1].strip()
    except OSError:
        pass
    return platform.processor() or None


def memory_total_bytes():
    try:
        for line in Path("/proc/meminfo").read_text(errors="replace").splitlines():
            if line.startswith("MemTotal:"):
                return int(line.split()[1]) * 1024
    except (OSError, ValueError, IndexError):
        pass
    return None


def source_metadata(environment):
    """Record revision and a dirty flag without persisting changed file names."""
    revision = optional_command_output(
        ["git", "-C", str(PROJECT_ROOT), "rev-parse", "HEAD"], environment
    )
    status = optional_command_output(
        ["git", "-C", str(PROJECT_ROOT), "status", "--porcelain"],
        environment,
    )
    return {
        "revision": revision,
        "tree_dirty": None if status is None else bool(status.strip()),
        "dirty_scope": "any tracked or untracked change; file names are intentionally not recorded",
    }


def environment_metadata(environment):
    return {
        "os": platform.platform(),
        "kernel": platform.release(),
        "machine": platform.machine(),
        "cpu_model": cpu_model(),
        "cpu_count": os.cpu_count(),
        "memory_bytes": memory_total_bytes(),
        "go": first_line(optional_command_output(["go", "version"], environment)),
        "git": first_line(optional_command_output(["git", "--version"], environment)),
        "python": platform.python_version(),
        "zlib": zlib.ZLIB_VERSION,
        "zlib_runtime": zlib.ZLIB_RUNTIME_VERSION,
        "source": source_metadata(environment),
        "credential_environment_removed": list(CREDENTIAL_ENV),
        "git_environment_removed": list(GIT_ISOLATION_ENV),
        "http_proxy_bypassed": ["127.0.0.1", "localhost"],
    }


def positive_int(text):
    try:
        value = int(text)
    except ValueError as error:
        raise argparse.ArgumentTypeError(f"not an integer: {text}") from error
    if value <= 0:
        raise argparse.ArgumentTypeError("must be greater than zero")
    return value


def parse_counts(text):
    parts = [part.strip() for part in text.split(",")]
    if not parts or any(not part for part in parts):
        raise BenchmarkError("--counts must be a comma-separated list of nonnegative integers")
    try:
        values = [int(part) for part in parts]
    except ValueError as error:
        raise BenchmarkError("--counts must be a comma-separated list of nonnegative integers") from error
    if any(value < 0 for value in values):
        raise BenchmarkError("--counts values must not be negative")
    if len(set(values)) != len(values):
        raise BenchmarkError("--counts values must be unique")
    return sorted(values)


def parse_arguments(argv):
    parser = argparse.ArgumentParser(
        description="Reproducible TOUKO CLI/HTTP baseline on freshly generated galleries.",
        epilog="The root is retained for inspection. See docs/benchmark.md.",
    )
    parser.add_argument(
        "--root",
        required=True,
        help="New or empty directory that owns all fixtures, galleries and results",
    )
    parser.add_argument(
        "--binary",
        help="Existing touko binary to measure (default: build into ROOT/bin/touko)",
    )
    default_counts = ",".join(str(value) for value in DEFAULT_COUNTS)
    parser.add_argument(
        "--counts",
        default=default_counts,
        help=f"Comma-separated committed gallery cardinalities (default: {default_counts})",
    )
    parser.add_argument(
        "--repeat",
        type=positive_int,
        default=DEFAULT_REPEAT,
        help=f"Independent samples per metric (default: {DEFAULT_REPEAT})",
    )
    parser.add_argument(
        "--batch",
        type=positive_int,
        default=DEFAULT_BATCH,
        help=f"Images staged and committed per mutating repetition (default: {DEFAULT_BATCH})",
    )
    parser.add_argument(
        "--prepare-only",
        action="store_true",
        help="Build fixtures and committed galleries, then stop before timing",
    )
    arguments = parser.parse_args(argv)
    try:
        arguments.count_values = parse_counts(arguments.counts)
    except BenchmarkError as error:
        parser.error(str(error))
    return arguments


def prepare_root(raw):
    """Accept only a nonexistent or empty non-symlink directory."""
    path = Path(raw).expanduser()
    if path.is_symlink():
        raise BenchmarkError(f"--root must not be a symlink: {path}")
    if path.exists():
        if not path.is_dir():
            raise BenchmarkError(f"--root must be a directory: {path}")
        try:
            next(path.iterdir())
        except StopIteration:
            pass
        else:
            raise BenchmarkError(f"--root must be empty; refusing to touch {path}")
    else:
        try:
            path.mkdir(parents=True)
        except OSError as error:
            raise BenchmarkError(f"create --root {path}: {error}") from error
    resolved = path.resolve()
    require(resolved.is_dir(), f"--root is not a directory after preparation: {resolved}")
    return resolved


def prepare_binary(root, supplied, environment):
    """Build the real CLI into the fresh root, or validate an explicit binary."""
    if supplied:
        path = Path(supplied).expanduser().resolve()
        require(path.is_file(), f"--binary is not a regular file: {path}")
        require(os.access(path, os.X_OK), f"--binary is not executable: {path}")
        return path, None, False

    if shutil.which("go") is None:
        raise BenchmarkError("go is required to build the CLI; pass --binary to use an existing binary")
    require((PROJECT_ROOT / "go.mod").is_file(), f"go.mod not found under {PROJECT_ROOT}")
    require((PROJECT_ROOT / "cmd" / "touko").is_dir(), f"cmd/touko not found under {PROJECT_ROOT}")
    binary = root / "bin" / "touko"
    binary.parent.mkdir(parents=True, exist_ok=True)
    command = [
        "go",
        "build",
        "-trimpath",
        "-buildvcs=false",
        "-o",
        str(binary),
        "./cmd/touko",
    ]
    print(f"[build] {shlex.join(command)}", flush=True)
    started = time.perf_counter()
    try:
        result = subprocess.run(
            command,
            cwd=str(PROJECT_ROOT),
            env=environment,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=COMMAND_TIMEOUT,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        raise BenchmarkError(f"build failed: {error}") from error
    elapsed = time.perf_counter() - started
    if result.returncode != 0:
        raise BenchmarkError(
            "build failed: "
            + result.stderr.decode("utf-8", "replace").strip()
        )
    require(binary.is_file(), "go build did not produce a binary")
    return binary, elapsed, True


def binary_metadata(binary):
    stat = binary.stat()
    return {
        "path": str(binary),
        "size_bytes": stat.st_size,
        "sha256": sha256_file(binary),
    }

#!/usr/bin/env python3
"""Loopback server lifecycle, HTTP reads and state validation for the local benchmark."""

from __future__ import annotations

import json
import os
import re
import select
import shlex
import signal
import statistics
import subprocess
import time
import urllib.error
from pathlib import Path

from benchmark_core import (
    HTTP_OPENER,
    HTTP_TIMEOUT,
    SHUTDOWN_TIMEOUT,
    STARTUP_TIMEOUT,
    BenchmarkError,
    require,
)

def start_server(binary, state, environment, cwd):
    command = [
        str(binary),
        "--state-dir",
        str(state),
        "serve",
        "--port",
        "0",
        "--no-open",
    ]
    try:
        return subprocess.Popen(
            command,
            cwd=str(cwd),
            env=environment,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
    except OSError as error:
        raise BenchmarkError(f"{shlex.join(command)}: {error}") from error


def exited_stderr(process):
    if process.stderr is None or process.poll() is None:
        return ""
    try:
        return process.stderr.read().decode("utf-8", "replace").strip()
    except (OSError, ValueError):
        return ""


def read_server_startup(process, deadline, state):
    require(process.stdout is not None, "serve stdout pipe is unavailable")
    descriptor = process.stdout.fileno()
    os.set_blocking(descriptor, False)
    buffer = b""
    while True:
        if process.poll() is not None:
            detail = exited_stderr(process)
            raise BenchmarkError(
                f"serve exited with status {process.returncode} before printing its URL"
                + (f": {detail}" if detail else "")
            )
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise BenchmarkError("serve did not print its loopback URL within the timeout")
        readable, _, _ = select.select([descriptor], [], [], min(0.1, remaining))
        if not readable:
            continue
        try:
            chunk = os.read(descriptor, 65536)
        except BlockingIOError:
            continue
        if not chunk:
            raise BenchmarkError("serve closed stdout before printing its loopback URL")
        buffer += chunk
        require(len(buffer) <= 1_000_000, "serve printed an unexpectedly large startup banner")
        text = buffer.decode("utf-8", "replace")
        url_match = re.search(
            r"^TOUKO Webview: (http://127\.0\.0\.1:\d+)$", text, re.MULTILINE
        )
        state_match = re.search(r"^State: (.+)$", text, re.MULTILINE)
        if url_match and state_match:
            url = url_match.group(1)
            printed_state = Path(state_match.group(1).strip())
            require(
                printed_state.is_absolute(),
                f"serve printed a non-absolute state path: {printed_state}",
            )
            require(
                printed_state.resolve() == Path(state).resolve(),
                f"serve opened {printed_state}, expected {state}",
            )
            port = int(url.rsplit(":", 1)[1])
            require(port > 0, "serve did not select a nonzero loopback port")
            return url


def stop_server(process):
    """Stop only this benchmark's child with SIGTERM, then a bounded kill."""
    killed = False
    if process.poll() is None:
        try:
            process.send_signal(signal.SIGTERM)
        except ProcessLookupError:
            pass
        try:
            process.wait(timeout=SHUTDOWN_TIMEOUT)
        except subprocess.TimeoutExpired:
            process.kill()
            killed = True
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                pass
    stderr = b""
    if process.stderr is not None:
        try:
            if process.poll() is not None:
                stderr = process.stderr.read()
        except (OSError, ValueError):
            pass
        finally:
            try:
                process.stderr.close()
            except OSError:
                pass
    if process.stdout is not None:
        try:
            process.stdout.close()
        except OSError:
            pass
    if killed:
        raise BenchmarkError("serve did not stop gracefully within the shutdown timeout")
    if process.returncode != 0:
        raise BenchmarkError(
            f"serve exited with status {process.returncode}: "
            f"{stderr.decode('utf-8', 'replace').strip()}"
        )


def stop_server_quietly(process):
    try:
        stop_server(process)
    except Exception:
        pass


def http_read(url):
    try:
        with HTTP_OPENER.open(url, timeout=HTTP_TIMEOUT) as response:
            status = response.status
            headers = {key.lower(): value for key, value in response.headers.items()}
            body = response.read()
    except urllib.error.HTTPError as error:
        detail = error.read().decode("utf-8", "replace")[:1000]
        raise BenchmarkError(f"GET {url} returned HTTP {error.code}: {detail}") from error
    except (urllib.error.URLError, OSError) as error:
        raise BenchmarkError(f"GET {url} failed: {error}") from error
    return status, headers, body


def parse_json_body(url, body):
    try:
        return json.loads(body.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as error:
        raise BenchmarkError(f"GET {url} did not return JSON: {error}") from error


def validate_state(payload, expected_assets):
    require(isinstance(payload, dict), "state response is not an object")
    require(payload.get("initialized") is True, "gallery state is not initialized")
    assets = payload.get("assets")
    require(isinstance(assets, list), "state assets is not a list")
    require(
        len(assets) == expected_assets,
        f"state returned {len(assets)} assets, expected {expected_assets}",
    )
    changes = payload.get("changes")
    require(isinstance(changes, list), "state changes is not a list")
    require(changes == [], "committed gallery state unexpectedly has staged changes")
    head = payload.get("head")
    require(isinstance(head, str) and bool(head), "state head is empty")
    for view in assets:
        require(view.get("state") == "committed", "state contains a non-committed asset")
    return assets


def summarize_metric(samples, skipped=None):
    values = [sample["seconds"] for sample in samples]
    metric = {
        "unit": "seconds",
        "n": len(values),
        "samples": samples,
        "median_seconds": statistics.median(values) if values else None,
        "min_seconds": min(values) if values else None,
        "max_seconds": max(values) if values else None,
    }
    if skipped:
        metric["skipped"] = skipped
    return metric

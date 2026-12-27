#!/usr/bin/env python3
"""Measure TOUKO's local CLI and HTTP baseline on reproducible fixtures.

The script builds (or accepts) the real `touko` binary, generates deterministic
PNG fixtures and fresh local Git galleries outside any existing TOUKO state, and
records raw per-sample timings plus medians in `<root>/benchmark.json`.

Every run owns a brand-new root. Fixtures, galleries, states and results stay
there for inspection; nothing is written into an existing gallery or exported
as project source. Python's standard library is the only Python dependency.

Run:

    ROOT=$(mktemp -d "${TMPDIR:-/tmp}/touko-benchmark.XXXXXXXX")
    python3 scripts/benchmark.py --root "$ROOT"

See docs/benchmark.md for metric definitions, the retained layout and the
separate Linux RSS profiling workflow.
"""

from __future__ import annotations

import os
import sys

_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if _SCRIPT_DIR not in sys.path:
    sys.path.insert(0, _SCRIPT_DIR)
    _added_script_dir = True
else:
    _added_script_dir = False

from benchmark_cli import (
    build_manifest,
    execute,
    main,
    print_summary,
    write_manifest,
)
from benchmark_core import (
    BASELINE_ADD_CHUNK,
    COMMAND_TIMEOUT,
    CREDENTIAL_ENV,
    DEFAULT_BATCH,
    DEFAULT_COUNTS,
    DEFAULT_REPEAT,
    GIT_ISOLATION_ENV,
    HEIGHT,
    HTTP_OPENER,
    HTTP_TIMEOUT,
    METRICS,
    PNG_SIGNATURE,
    PROJECT_ROOT,
    SCHEMA,
    SEED,
    SHUTDOWN_TIMEOUT,
    STARTUP_TIMEOUT,
    WIDTH,
    BenchmarkError,
    binary_metadata,
    child_environment,
    command_output,
    cpu_model,
    environment_metadata,
    first_line,
    memory_total_bytes,
    optional_command_output,
    parse_arguments,
    parse_counts,
    positive_int,
    prepare_binary,
    prepare_root,
    require,
    sha256_bytes,
    sha256_file,
    source_metadata,
)
from benchmark_fixtures import (
    create_fixtures,
    make_png,
    png_chunk,
    summarize_fixtures,
    write_fixture_set,
)
from benchmark_measure import desktop_profiling_metadata, measure_scenario
from benchmark_server import (
    exited_stderr,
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
    add_baseline_images,
    cli_call,
    cli_json,
    clone_gallery,
    decode_json,
    gallery_head,
    prepare_baseline,
    prepare_mutation,
    prepare_read_state,
    run_git,
)

if _added_script_dir:
    sys.path.remove(_SCRIPT_DIR)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

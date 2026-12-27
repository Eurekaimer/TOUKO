#!/usr/bin/env python3
"""Measure one-image uploads against an isolated GitHub branch and R2 prefix.

The harness runs the four required cells (old/new binary x R2 on/off), three
repetitions each, over the same 200 images. Every image is staged and committed
on its own. The timed operations run through ``scripts/benchmark-upload-go``,
which calls the production ``internal/cli`` entry point in-process and measures
the add and commit phases with Go's monotonic ``time.Since`` clock. The runner is
compiled from a temporary instrumented copy of each source tree (see
``benchmark-upload-go/instrument.py``): the copy adds only phase-recording spans,
so the measured pipeline is the production one and the source checkout stays
untouched. The Python side prepares state, invokes the runner and aggregates the
per-image phase records into per-cell and four-group CSV/JSON/Markdown summaries.
A phase that did not run is reported as unavailable (null), never as zero.

A measured operation is never retried. On the first add or commit failure the
cell stops, keeps the partial raw data and is marked incomplete; failed attempts
are never folded into the statistics.

Isolation and safety:

* a fresh state directory per cell under a new temporary root;
* a unique GitHub branch per cell (created from the repository's base branch);
* a private GitHub repository, and one of two R2 modes:
  * private mode uses a user-supplied dedicated private R2 bucket (there is no
    production-bucket default; the corpus may contain private screenshots);
  * published mode uses the workspace production bucket only with
    ``--published-mapping``, after every input file matches a migrated mapping
    row by SHA-256 and size and every unique content is re-fetched from its
    public R2 URL and hashed outside timing;
* a unique namespace per cell, which is also the R2 object prefix
  ``objects/<namespace>/``. Published mode always generates a 128-bit random
  prefix; custom prefixes are rejected there;
* in private mode, a non-routable ``*.invalid`` public base URL. That value is
  benchmark metadata only and does not make a public bucket private;
* an exact per-run R2 ownership inventory. This tool never deletes objects and
  never lists a bucket for prefix deletion. R2 conditional DELETE cannot
  guarantee atomicity; remove exact listed paths (or the whole temporary
  private bucket) outside this harness only after confirming ownership.

The optional ``--hash-only`` mode reproduces the separate in-memory SHA-256
microbenchmark with Go timing. It is not upload-stage timing and is never mixed
into the upload statistics.
"""

import argparse
import hashlib
import hmac
import os
import re
import secrets
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from urllib.parse import urlparse

_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if _SCRIPT_DIR not in sys.path:
    sys.path.insert(0, _SCRIPT_DIR)
    _added_script_dir = True
else:
    _added_script_dir = False

from benchmark_upload_core import (
    EXCLUSIVE_PHASES,
    FIELDS,
    LABELS,
    NESTED_PHASES,
    PHASE_DEFINITIONS,
    PHASES,
    PUBLISHED_FETCH_ATTEMPTS,
    PUBLISHED_PREFIX_BYTES,
    PUBLISHED_PREFIX_PREFIX,
    R2_DEFAULT_PUBLIC_BASE,
    R2_STATES,
    _ns,
    _sum_present,
    derive_phases,
    normalise_record,
)
from benchmark_upload_published import (
    _NoRedirect,
    load_published_mapping,
    public_base_origin,
    url_under_public_base,
)
from benchmark_upload_report import (
    run_hash_bench,
    write_cell_outputs,
    write_group_csv,
    write_matrix_outputs,
    write_r2_inventory,
    write_setup_failure,
)
from benchmark_upload_stats import (
    aggregate_cells,
    compare_groups,
    empty_metrics,
    fmt,
    metric_stats,
    percentile,
    phase_metrics,
    phase_shares,
    summarise,
)
from benchmark_upload_support import (
    analyse_corpus,
    binary_build_info,
    build_runner,
    command_env,
    configure_state,
    configured_workspace,
    create_branch,
    die,
    ensure_clean_base,
    ensure_private_repo,
    file_sha256,
    gh_api,
    git_head,
    go_directive,
    image_files,
    instrument,
    key_values,
    measure_cell,
    probe_r2,
    repo_default_branch,
    run_checked,
    source_dirty,
    unique_base,
    utc_stamp,
    write_config_with_r2,
    write_json,
)

if _added_script_dir:
    sys.path.remove(_SCRIPT_DIR)

def fetch_public_content(url, expected_sha256, expected_size, timeout, attempts=PUBLISHED_FETCH_ATTEMPTS):
    """Fetch one already-public object outside timing and verify its bytes.

    No credential is attached: the request carries only a fixed User-Agent.
    Redirects, non-200 responses, oversized/truncated bodies and digest
    mismatches fail closed. Only timeouts and 5xx responses are retried, and
    only during untimed setup.
    """
    try:
        parsed = urlparse(url)
    except ValueError:
        die(f"published content URL is invalid: {url!r}")
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        die(f"published content URL must be HTTP(S): {url!r}")
    if parsed.username or parsed.password:
        die("published content URL must not contain credentials")
    opener = urllib.request.build_opener(_NoRedirect)
    attempts = max(1, attempts)
    for attempt in range(1, attempts + 1):
        try:
            request = urllib.request.Request(
                url,
                headers={
                    "User-Agent": "touko-benchmark-upload/1",
                    "Accept-Encoding": "identity",
                },
            )
            with opener.open(request, timeout=timeout) as response:
                status = getattr(response, "status", 200)
                if status != 200:
                    die(f"published content GET returned HTTP {status} for {url}")
                declared = response.headers.get("Content-Length")
                if declared is not None:
                    try:
                        declared_size = int(declared)
                    except ValueError:
                        die(f"published content GET returned an invalid Content-Length for {url}")
                    if declared_size != expected_size:
                        die(
                            f"published content size mismatch for {url}: "
                            f"Content-Length {declared_size} != {expected_size}"
                        )
                digest = hashlib.sha256()
                total = 0
                while True:
                    chunk = response.read(1 << 20)
                    if not chunk:
                        break
                    total += len(chunk)
                    if total > expected_size:
                        die(
                            f"published content size mismatch for {url}: "
                            f"body exceeds {expected_size} bytes"
                        )
                    digest.update(chunk)
        except urllib.error.HTTPError as error:
            if error.code >= 500 and attempt < attempts:
                time.sleep(0.5 * attempt)
                continue
            die(f"published content GET failed for {url}: HTTP {error.code}")
        except (urllib.error.URLError, TimeoutError, socket.timeout) as error:
            if attempt < attempts:
                time.sleep(0.5 * attempt)
                continue
            die(f"published content GET failed for {url}: {error}")
        if total != expected_size:
            die(
                f"published content size mismatch for {url}: "
                f"received {total} bytes, expected {expected_size}"
            )
        actual = digest.hexdigest()
        if not hmac.compare_digest(actual, expected_sha256):
            die(
                f"published content SHA-256 mismatch for {url}: "
                f"received {actual}, expected {expected_sha256}"
            )
        return total
    die(f"published content GET failed for {url}")


def verify_published_corpus(images, entries, base, timeout):
    """Prove every input file is already public before any remote write.

    The mapping is not trusted on its own: each input file must match a
    migrated row by SHA-256 and size, the row URL must be under the exact
    configured HTTPS origin/base path, and one GET per unique content must
    return bytes with the same SHA-256 and size.
    """
    by_content = {}
    for entry in entries:
        if not url_under_public_base(entry["new_r2_url"], base):
            die(
                f"published mapping URL for {entry['new_path']} is outside the configured "
                f"HTTPS public base: {entry['new_r2_url']}"
            )
        by_content.setdefault((entry["sha256"], entry["size_bytes"]), []).append(entry)

    unique = {}
    input_bytes = 0
    for image in images:
        try:
            size = os.path.getsize(image)
            sha256 = file_sha256(image)
        except OSError as error:
            die(f"cannot inspect input image {image}: {error}")
        input_bytes += size
        matches = by_content.get((sha256, size))
        if not matches:
            die(
                f"input image {image} (sha256 {sha256}, {size} bytes) has no migrated "
                "published mapping entry; refusing to use the production bucket"
            )
        unique.setdefault((sha256, size), matches[0]["new_r2_url"])

    contents = []
    unique_bytes = 0
    for (sha256, size), url in sorted(unique.items()):
        fetch_public_content(url, sha256, size, timeout)
        unique_bytes += size
        contents.append({"sha256": sha256, "size_bytes": size, "url": url})
    return {
        "entries": len(entries),
        "input_files": len(images),
        "input_bytes": input_bytes,
        "unique_contents": len(contents),
        "unique_content_bytes": unique_bytes,
        "contents": contents,
    }


def state_r2_config(r2_state, r2):
    """Return the R2 config only for the R2-on cell, never a boolean."""
    return r2 if r2_state == "on" else None


def resolve_r2_settings(
    workspace,
    *,
    bucket,
    endpoint,
    public_base,
    private_confirmed,
    prefix,
    published_mapping,
    credentials,
    images,
    timeout,
    stamp,
):
    """Resolve private mode or the fail-closed published-production mode."""
    configured = workspace.get("cloudflare") or {}
    if not isinstance(configured, dict):
        die("default TOUKO workspace Cloudflare config is not an object")

    if published_mapping:
        if private_confirmed:
            die("--r2-bucket-private cannot be combined with --published-mapping")
        if prefix:
            die("--r2-prefix is not allowed with --published-mapping; the benchmark generates a random prefix")
        if public_base is not None:
            die("--r2-public-base is fixed by the workspace config in --published-mapping mode")
        configured_bucket = configured.get("bucket")
        configured_endpoint = configured.get("endpoint")
        configured_base = configured.get("public_base_url")
        if not isinstance(configured_bucket, str) or not configured_bucket:
            die("--published-mapping requires a default workspace Cloudflare bucket")
        if not isinstance(configured_endpoint, str) or not configured_endpoint:
            die("--published-mapping requires a default workspace Cloudflare endpoint")
        if bucket and bucket != configured_bucket:
            die(
                f"--r2-bucket {bucket!r} does not match the default workspace bucket "
                f"{configured_bucket!r}"
            )
        if endpoint and endpoint.rstrip("/") != configured_endpoint.rstrip("/"):
            die(
                f"--r2-endpoint {endpoint!r} does not match the default workspace endpoint "
                f"{configured_endpoint!r}"
            )
        if re.search(r"[/\\\s]", configured_bucket):
            die("the configured R2 bucket name contains a path separator or whitespace")
        base = public_base_origin(configured_base)
        mapping_path = os.path.abspath(os.path.expanduser(published_mapping))
        entries = load_published_mapping(mapping_path)
        report = verify_published_corpus(images, entries, base, timeout)
        report["mapping"] = mapping_path
        report["mapping_sha256"] = file_sha256(mapping_path)
        report["public_base_url"] = configured_base
        return {
            "mode": "published",
            "endpoint": configured_endpoint,
            "bucket": configured_bucket,
            "public_base_url": configured_base,
            "credentials": credentials,
            "prefix": PUBLISHED_PREFIX_PREFIX
            + secrets.token_hex(PUBLISHED_PREFIX_BYTES),
            "private_bucket_confirmed": False,
            "published": report,
        }

    if not bucket or not endpoint:
        die(
            "the R2-on groups require a dedicated private bucket: pass --r2-endpoint and "
            "--r2-bucket. The production bucket is only allowed with --published-mapping "
            "after its bytes are proven already public."
        )
    if bucket == configured.get("bucket"):
        die(
            "refusing to benchmark against the default workspace's R2 bucket; pass "
            "--published-mapping only when every input file is already public and verified"
        )
    if re.search(r"[/\\\s]", bucket):
        die("--r2-bucket must be a bucket name without path separators or whitespace")
    if not private_confirmed:
        die(
            "pass --r2-bucket-private only after verifying the bucket is dedicated to this run, "
            "private, and has no public access; the corpus contains private screenshots"
        )
    base_url = public_base or R2_DEFAULT_PUBLIC_BASE
    try:
        parsed = urlparse(base_url)
    except ValueError:
        die(f"invalid --r2-public-base: {base_url!r}")
    if (
        parsed.scheme != "https"
        or not parsed.hostname
        or not parsed.hostname.endswith(".invalid")
    ):
        die(
            "--r2-public-base must be a non-routable https://*.invalid placeholder. "
            "It is benchmark metadata only and does not make a public bucket private."
        )
    resolved_prefix = (prefix or "").strip().lower() or f"benchmark-{stamp.lower()}"
    if not re.fullmatch(r"[a-z0-9][a-z0-9_-]*", resolved_prefix):
        die("--r2-prefix must be a lowercase slug using [a-z0-9_-]")
    if len(resolved_prefix) > 40:
        die("--r2-prefix must be at most 40 characters")
    return {
        "mode": "private",
        "endpoint": endpoint,
        "bucket": bucket,
        "public_base_url": base_url,
        "credentials": credentials,
        "prefix": resolved_prefix,
        "private_bucket_confirmed": True,
        "published": None,
    }


def main():
    parser = argparse.ArgumentParser(
        description="Measure the four old/new x R2 on/off upload groups with Go phase timing."
    )
    parser.add_argument("--binary", action="append", default=[], help="LABEL=PATH (old and new)")
    parser.add_argument("--source", action="append", default=[], help="LABEL=DIR to build the Go timing runner")
    parser.add_argument(
        "--webp",
        action="store_true",
        help="pass --webp to add for both builds; without it the webp phase is unavailable",
    )
    parser.add_argument(
        "--allow-dirty-source",
        action="store_true",
        help="allow building the timing runner from a checkout with tracked changes",
    )
    parser.add_argument("--repo", help="dedicated OWNER/REPO for the benchmark")
    parser.add_argument("--base-branch", default="", help="branch to fork each cell from (default: repository default)")
    parser.add_argument("--branch-template", default="benchmark/{stamp}/{label}-r2{r2}-r{rep}")
    parser.add_argument("--create-repo", action="store_true", help="create the private repository with a README if missing")
    parser.add_argument("--no-create-branches", action="store_true", help="use branches that already exist")
    parser.add_argument("--images", required=True, help="directory containing exactly the expected images")
    parser.add_argument("--expect-images", type=int, default=200)
    parser.add_argument("--expect-bytes", type=int, default=0, help="optional exact total byte count")
    parser.add_argument("--repetitions", type=int, default=3)
    parser.add_argument(
        "--r2-prefix",
        default="",
        help="unique namespace prefix (default: benchmark-<stamp>; forbidden with --published-mapping)",
    )
    parser.add_argument("--r2-endpoint", default="", help="R2 endpoint; defaults to the workspace value with --published-mapping")
    parser.add_argument("--r2-bucket", default="", help="R2 bucket; defaults to the workspace production bucket only with --published-mapping")
    parser.add_argument(
        "--r2-public-base",
        default=None,
        help="private mode only: non-routable https://*.invalid placeholder (metadata, not privacy)",
    )
    parser.add_argument(
        "--r2-bucket-private",
        action="store_true",
        help="private mode only: confirm the supplied bucket is dedicated to this run and has no public access",
    )
    parser.add_argument(
        "--published-mapping",
        default="",
        help=(
            "migration/url-mapping.json whose rows prove every input file is already public; "
            "enables the workspace production bucket only after every unique content is fetched and verified"
        ),
    )
    parser.add_argument("--credentials", default=os.path.expanduser("~/.local/share/touko/cloudflare/credentials.json"))
    parser.add_argument("--root", default="", help="new or empty root for state and runner builds")
    parser.add_argument("--out-dir", default=os.path.join("benchmarks", "results"))
    parser.add_argument("--timeout", type=int, default=900, help="per operation timeout in seconds")
    parser.add_argument("--hash-bench", action="store_true", help="run the separate SHA-256 microbenchmark after the matrix")
    parser.add_argument("--hash-only", action="store_true", help="run only the SHA-256 microbenchmark")
    parser.add_argument("--hash-repeats", type=int, default=3)
    args = parser.parse_args()

    if args.repetitions < 1:
        die("--repetitions must be at least 1")
    if args.expect_images < 1:
        die("--expect-images must be positive")
    if args.hash_repeats < 1:
        die("--hash-repeats must be at least 1")

    args.images = os.path.abspath(os.path.expanduser(args.images))
    images = image_files(args.images, args.expect_images)
    total_bytes = sum(os.path.getsize(image) for image in images)
    if args.expect_bytes and total_bytes != args.expect_bytes:
        die(f"expected {args.expect_bytes} bytes in {args.images}, found {total_bytes}")
    corpus = analyse_corpus(images)

    binaries = key_values(args.binary, "--binary")
    sources = key_values(args.source, "--source")
    stamp = utc_stamp()

    if args.root:
        root = os.path.abspath(os.path.expanduser(args.root))
        if os.path.exists(root):
            if not os.path.isdir(root):
                die(f"--root is not a directory: {root}")
            if os.listdir(root):
                die(f"--root must be new or empty: {root}")
        else:
            os.makedirs(root, mode=0o700)
    else:
        root = tempfile.mkdtemp(prefix="touko-upload-benchmark.")
    out_dir = os.path.abspath(os.path.expanduser(args.out_dir))
    os.makedirs(out_dir, exist_ok=True)

    env = command_env()
    token_exported = False
    if not env.get("GITHUB_TOKEN"):
        try:
            token = subprocess.run(
                ["gh", "auth", "token", "--hostname", "github.com"],
                capture_output=True,
                text=True,
                timeout=30,
            )
        except (OSError, subprocess.SubprocessError):
            token = None
        if token is not None and token.returncode == 0 and token.stdout.strip():
            env["GITHUB_TOKEN"] = token.stdout.strip()
            token_exported = True
    env.pop("GH_TOKEN", None)

    template = os.path.join(
        os.path.dirname(os.path.abspath(__file__)), "benchmark-upload-go", "main.go.tmpl"
    )
    if not os.path.isfile(template):
        die(f"missing Go runner template: {template}")

    runner_meta = {}
    runner_paths = {}
    build_labels = set(sources) if args.hash_only else set(sources) | set(binaries)
    for label in sorted(build_labels):
        if label not in sources:
            die(f"no --source for label {label!r}")
        path, dirty, instrumentation = build_runner(
            sources[label],
            label,
            root,
            template,
            env,
            max(args.timeout, 1800),
            args.allow_dirty_source,
        )
        runner_paths[label] = path
        runner_meta[label] = {
            "runner": path,
            "runner_sha256": file_sha256(path),
            "source": sources[label],
            "source_head": git_head(sources[label]),
            "source_dirty": dirty,
            "instrumentation": instrumentation,
        }

    if args.hash_only:
        if not runner_paths:
            die("--hash-only requires --source")
        for label in sorted(runner_paths):
            run_hash_bench(
                runner_paths[label],
                runner_meta[label],
                images,
                out_dir,
                stamp,
                label,
                args.hash_repeats,
                args.timeout,
            )
        print(f"root: {root}", flush=True)
        return 0

    if not args.repo:
        die("--repo is required for the four-group matrix")
    if args.repo.count("/") != 1:
        die("--repo must be OWNER/REPO")
    workspace = configured_workspace()
    configured_repo = f"{workspace.get('owner', '')}/{workspace.get('name', '')}"
    if workspace.get("backend") == "github" and args.repo.lower() == configured_repo.lower():
        die("refusing to benchmark against the default workspace's GitHub repository")
    binary_meta = {}
    for label in LABELS:
        if label not in binaries:
            die(f"--binary {label}=PATH is required")
        if not os.path.isfile(binaries[label]):
            die(f"binary for {label} does not exist: {binaries[label]}")
        if label not in runner_paths:
            die(f"--source {label}=DIR is required")
        build = binary_build_info(binaries[label])
        revision = build.get("vcs.revision")
        source_head = runner_meta[label]["source_head"]
        if revision and source_head and revision != source_head:
            die(
                f"binary {label} was built from {revision}, but its source is at {source_head}; "
                "the Go timing runner would measure different code. Use a clean checkout at the "
                "binary revision or rebuild both from the same source."
            )
        if build.get("vcs.modified") == "true":
            print(
                f"warning: binary {label} reports vcs.modified=true; record this caveat",
                file=sys.stderr,
            )
        binary_meta[label] = {
            "path": binaries[label],
            "sha256": file_sha256(binaries[label]),
            "vcs_revision": revision,
            "vcs_modified": build.get("vcs.modified"),
            "vcs_time": build.get("vcs.time"),
        }
    r2_credentials = os.path.abspath(os.path.expanduser(args.credentials))
    if not os.path.isfile(r2_credentials):
        die(f"R2 credentials file not found: {r2_credentials}")
    r2 = resolve_r2_settings(
        workspace,
        bucket=args.r2_bucket,
        endpoint=args.r2_endpoint,
        public_base=args.r2_public_base,
        private_confirmed=args.r2_bucket_private,
        prefix=args.r2_prefix,
        published_mapping=args.published_mapping,
        credentials=r2_credentials,
        images=images,
        timeout=min(args.timeout, 120),
        stamp=stamp,
    )
    r2_prefix = r2["prefix"]
    print(
        f"R2 mode={r2['mode']} bucket={r2['bucket']} prefix={r2_prefix}",
        flush=True,
    )
    published_report = r2.pop("published")
    if published_report:
        proof_base = unique_base(out_dir, f"upload-benchmark-{stamp}-published-proof")
        write_json(proof_base + ".json", published_report)
        r2["published"] = {
            key: value
            for key, value in published_report.items()
            if key != "contents"
        }
        r2["published"]["proof"] = proof_base + ".json"
        print(
            f"published proof: {published_report['unique_contents']} unique content(s), "
            f"{published_report['unique_content_bytes']} bytes -> {proof_base}.json",
            flush=True,
        )
    probe_key = f"objects/{r2_prefix}-probe/zz-benchmark-probe-does-not-exist"
    r2_probe = probe_r2(
        runner_paths["new"],
        r2["endpoint"],
        r2["bucket"],
        r2["public_base_url"],
        r2_credentials,
        probe_key,
        args.timeout,
    )
    base_branch = args.base_branch
    if not args.no_create_branches and not base_branch:
        base_branch = repo_default_branch(args.repo, args.create_repo, args.timeout)
    ensure_private_repo(args.repo, args.timeout)
    if base_branch:
        ensure_clean_base(args.repo, base_branch, args.timeout)

    metadata = {
        "schema": 3,
        "stamp": stamp,
        "repo": args.repo,
        "base_branch": base_branch,
        "images": os.path.abspath(args.images),
        "image_count": len(images),
        "expected_images": args.expect_images,
        "total_bytes": total_bytes,
        "corpus": corpus,
        "webp": {
            "convert": args.webp,
            "note": (
                "both add paths receive the same --webp value; "
                + ("WebP conversion ran and its phase is measured" if args.webp else "no image is re-encoded, so the webp phase is unavailable")
            ),
        },
        "repetitions": args.repetitions,
        "r2": {
            "mode": r2["mode"],
            "endpoint": r2["endpoint"],
            "bucket": r2["bucket"],
            "public_base_url": r2["public_base_url"],
            "prefix": r2_prefix,
            "private_bucket_confirmed": r2["private_bucket_confirmed"],
            "published_mapping": r2.get("published"),
            "probe": r2_probe,
        },
        "binaries": binary_meta,
        "instrumentation": {
            label: runner_meta[label]["instrumentation"] for label in runner_meta
        },
        "phase_definitions": PHASE_DEFINITIONS,
        "nested_phases": NESTED_PHASES,
        "root": root,
        "timing": (
            "Go time.Since spans inside the staged add and published commit; setup excluded; "
            "no measured retries; nested phases are marked and may overlap their parent"
        ),
        "measured_code": (
            "the runners compiled from instrumented temporary copies of the listed sources; "
            "the supplied binaries are used only for untimed repository/state setup"
        ),
        "token_exported": token_exported,
    }

    cells = []
    failures = []
    for label in LABELS:
        for r2_state in R2_STATES:
            for rep in range(1, args.repetitions + 1):
                cell_name = f"{label}-r2{r2_state}-r{rep}"
                namespace = re.sub(r"[^a-z0-9_-]+", "-", f"{r2_prefix}-{label}-{r2_state}-r{rep}").strip("-")
                namespace = namespace[:63].strip("-")
                values = {
                    "stamp": stamp.lower(),
                    "label": label,
                    "r2": r2_state,
                    "rep": rep,
                    "cell": cell_name,
                    "namespace": namespace,
                }
                branch = args.branch_template.format(**values)
                branch = re.sub(r"\s+", "-", branch).strip("/")
                state = os.path.join(root, "state", cell_name)
                base = unique_base(out_dir, f"upload-benchmark-{stamp}-{cell_name}")
                raw_path = base + ".jsonl"
                print(
                    f"=== {cell_name}: repo={args.repo} branch={branch} "
                    f"namespace={namespace} r2={r2_state}",
                    flush=True,
                )
                try:
                    if not args.no_create_branches:
                        create_branch(args.repo, base_branch, branch, args.timeout)
                    configure_state(
                        binaries[label],
                        state,
                        args.repo,
                        branch,
                        state_r2_config(r2_state, r2),
                        env,
                        args.timeout,
                    )
                    records, aborted_at, wall = measure_cell(
                        runner_paths[label],
                        state,
                        images,
                        namespace,
                        cell_name,
                        rep,
                        r2_state,
                        raw_path,
                        env,
                        args.timeout,
                        args.webp,
                    )
                except SystemExit as error:
                    failures.append(f"{cell_name}: {error}")
                    print(f"=== {cell_name}: SETUP FAILED: {error}", flush=True)
                    setup_summary = {
                        "expected_images": len(images),
                        "attempted": 0,
                        "succeeded": 0,
                        "failed": 0,
                        "complete": False,
                        "aborted_at": "setup",
                        "setup_error": str(error),
                        "total_bytes": 0,
                        "phases_available": False,
                        "phases_measured_images": 0,
                        "metrics": empty_metrics(),
                        "throughput_mb_s": None,
                    }
                    setup_metadata = {
                        **metadata,
                        "generated_at": datetime.now(timezone.utc).isoformat(),
                        "label": label,
                        "group": cell_name,
                        "r2": r2_state,
                        "rep": rep,
                        "branch": branch,
                        "namespace": namespace,
                        "r2_object_prefix": f"objects/{namespace}/",
                        "binary": binaries[label],
                        "binary_sha256": file_sha256(binaries[label]),
                        "runner": runner_paths[label],
                        "runner_sha256": runner_meta[label]["runner_sha256"],
                        "source": runner_meta[label]["source"],
                        "source_head": runner_meta[label]["source_head"],
                        "wall_seconds": 0.0,
                        "raw_jsonl": None,
                    }
                    write_setup_failure(base, setup_metadata, setup_summary)
                    cells.append(
                        {"metadata": setup_metadata, "summary": setup_summary, "records": []}
                    )
                    continue

                summary = summarise(records, len(images), aborted_at)
                cell_metadata = {
                    **metadata,
                    "generated_at": datetime.now(timezone.utc).isoformat(),
                    "label": label,
                    "group": cell_name,
                    "r2": r2_state,
                    "rep": rep,
                    "branch": branch,
                    "namespace": namespace,
                    "r2_object_prefix": f"objects/{namespace}/",
                    "binary": binaries[label],
                    "binary_sha256": file_sha256(binaries[label]),
                    "runner": runner_paths[label],
                    "runner_sha256": runner_meta[label]["runner_sha256"],
                    "source": runner_meta[label]["source"],
                    "source_head": runner_meta[label]["source_head"],
                    "wall_seconds": round(wall, 3),
                    "raw_jsonl": raw_path,
                }
                write_cell_outputs(base, cell_metadata, summary, records)
                cell = {
                    "metadata": cell_metadata,
                    "summary": summary,
                    "records": records,
                }
                cells.append(cell)
                print(
                    f"=== {cell_name}: {summary['succeeded']}/{summary['expected_images']} "
                    f"complete={summary['complete']} results={base}.json",
                    flush=True,
                )
                if not summary["complete"]:
                    failures.append(f"{cell_name}: incomplete ({summary['succeeded']}/{summary['expected_images']})")

    if not cells:
        die("no benchmark cell completed; inspect the errors above")
    inventory_base, violations = write_r2_inventory(out_dir, stamp, metadata, cells)
    metadata["r2"]["inventory"] = inventory_base + ".json"
    if violations:
        failures.append(f"{len(violations)} R2 object path(s) escaped their run namespace")
    groups = aggregate_cells(cells, args.repetitions)
    matrix_base = write_matrix_outputs(out_dir, stamp, metadata, cells, groups)
    print(f"matrix: {matrix_base}.json / {matrix_base}.md", flush=True)

    if args.hash_bench:
        for label in sorted(runner_paths):
            run_hash_bench(
                runner_paths[label],
                runner_meta[label],
                images,
                out_dir,
                stamp,
                label,
                args.hash_repeats,
                args.timeout,
            )

    print(f"root: {root}", flush=True)
    if failures:
        print("failures:", file=sys.stderr)
        for failure in failures:
            print(f"- {failure}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())

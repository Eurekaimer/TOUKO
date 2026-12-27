#!/usr/bin/env python3
"""Inside-namespace orchestration for the isolated PicGo/TOUKO benchmark.

This module runs only after ``picgo_benchmark.py`` has entered a user, mount and
network namespace and started the local TLS mock server on 127.0.0.1:443. It
prepares isolated TOUKO/PicGo state with fake credentials, executes the timed
CLI scenarios, validates every upload against the mock, and writes the manifest.
"""

from __future__ import annotations

import hashlib
import json
import os
import platform
import shutil
import subprocess
import time
from datetime import datetime, timezone
from pathlib import Path

import picgo_bench_mock as mock
import picgo_bench_stats as stats

PICGO_VERSION = "3.3.4"
R2_PLUGIN_NAME = "@tianlelyd/picgo-plugin-cloudflare-r2"
R2_PLUGIN_VERSION = "1.0.1"
FAKE_GITHUB_TOKEN = "benchmark-github-token-not-secret"
FAKE_R2_ACCESS_KEY = "benchmark-access-key-not-secret"
FAKE_R2_SECRET_KEY = "benchmark-secret-key-not-secret"
OWNER = "bench"
REPO = "repo"
BRANCH = "main"
MAX_SAMPLE_STDERR = 1200


class RunnerError(RuntimeError):
    pass


def utc_now() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def run_command(command: list[str], env: dict, timeout: float = 120.0, input_bytes: bytes | None = None) -> subprocess.CompletedProcess:
    try:
        return subprocess.run(
            command,
            input=input_bytes,
            stdin=subprocess.DEVNULL if input_bytes is None else None,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=timeout,
            check=False,
        )
    except (OSError, subprocess.SubprocessError) as error:
        raise RunnerError(f"cannot run {command[0]}: {error}") from error


def require_success(command: list[str], env: dict, label: str, timeout: float = 120.0) -> subprocess.CompletedProcess:
    proc = run_command(command, env, timeout=timeout)
    if proc.returncode != 0:
        stdout = proc.stdout.decode("utf-8", "replace")[-MAX_SAMPLE_STDERR:]
        stderr = proc.stderr.decode("utf-8", "replace")[-MAX_SAMPLE_STDERR:]
        raise RunnerError(f"{label} failed (exit {proc.returncode})\nstdout: {stdout}\nstderr: {stderr}")
    return proc


def parse_json_output(proc: subprocess.CompletedProcess, label: str) -> object:
    text = proc.stdout.decode("utf-8", "replace").strip()
    try:
        return json.loads(text)
    except json.JSONDecodeError:
        for line in reversed([item.strip() for item in text.splitlines() if item.strip()]):
            if line.startswith("[") or line.startswith("{"):
                try:
                    return json.loads(line)
                except json.JSONDecodeError:
                    continue
        raise RunnerError(
            f"{label}: output is not JSON; stdout={text[-600:]!r} "
            f"stderr={proc.stderr.decode('utf-8', 'replace')[-600:]!r}"
        )


class Context:
    def __init__(self, plan: dict, state: mock.MockState):
        self.plan = plan
        self.root = Path(plan["root"])
        self.state = state
        self.binary = plan["binary"]["path"]
        self.fixtures = plan["fixtures"]
        self.picgo_bin = plan["node"]["picgo_bin"]
        self.plugin_nm = plan["node"]["plugin_node_modules"]
        for name in ("home", "tmp", "xdg-config", "xdg-data", "xdg-cache"):
            (self.root / name).mkdir(parents=True, exist_ok=True)
        self.base_env = self._build_env()
        self.baseline_github = self.root / "touko-baseline-github"
        self.baseline_r2 = self.root / "touko-baseline-r2"
        self.picgo_github_template = self.root / "picgo-github-template"
        self.picgo_r2_template = self.root / "picgo-r2-template"
        self.startup_config = self.root / "picgo-startup-config"

    def _build_env(self) -> dict:
        ca = self.plan["ca_cert"]
        return {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "HOME": str(self.root / "home"),
            "TMPDIR": str(self.root / "tmp"),
            "XDG_CONFIG_HOME": str(self.root / "xdg-config"),
            "XDG_DATA_HOME": str(self.root / "xdg-data"),
            "XDG_CACHE_HOME": str(self.root / "xdg-cache"),
            "LANG": "C.UTF-8",
            "LC_ALL": "C.UTF-8",
            "TZ": "UTC",
            "GITHUB_TOKEN": FAKE_GITHUB_TOKEN,
            "SSL_CERT_FILE": ca,
            "NODE_EXTRA_CA_CERTS": ca,
            "NODE_NO_WARNINGS": "1",
            "NO_COLOR": "1",
            "GIT_TERMINAL_PROMPT": "0",
            "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_CONFIG_GLOBAL": "/dev/null",
            "GIT_AUTHOR_NAME": "TOUKO Benchmark",
            "GIT_AUTHOR_EMAIL": "benchmark@example.invalid",
            "GIT_COMMITTER_NAME": "TOUKO Benchmark",
            "GIT_COMMITTER_EMAIL": "benchmark@example.invalid",
        }


def write_secure(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    path.chmod(0o600)


def setup_touko_baseline(ctx: Context) -> str:
    state = ctx.state
    state.reset_run(0.0, reset_remote=True)
    state_dir = ctx.baseline_github
    if state_dir.exists():
        shutil.rmtree(state_dir)
    env = dict(ctx.base_env)
    require_success(
        [ctx.binary, "--state-dir", str(state_dir), "repo", "use", f"{OWNER}/{REPO}", "--branch", BRANCH, "--json"],
        env, "touko repo use",
    )
    require_success(
        [ctx.binary, "--state-dir", str(state_dir), "repo", "init", "--json"],
        env, "touko repo init",
    )
    proc = require_success(
        [ctx.binary, "--state-dir", str(state_dir), "sync", "--json"],
        env, "touko sync",
    )
    baseline_head = state.store.get_ref(BRANCH)
    if not baseline_head:
        raise RunnerError("mock remote lost its branch after TOUKO initialization")
    try:
        synced = json.loads(proc.stdout.decode("utf-8"))
    except json.JSONDecodeError as error:
        raise RunnerError(f"TOUKO sync produced invalid JSON: {error}") from error
    if synced.get("head") != baseline_head:
        raise RunnerError("TOUKO sync head does not match the mock remote head")
    if not (state_dir / "clone" / ".git").is_dir():
        raise RunnerError("TOUKO baseline did not create its Git checkout")
    state.baseline_sha = baseline_head
    return baseline_head


def setup_r2_baseline(ctx: Context) -> None:
    if ctx.baseline_r2.exists():
        shutil.rmtree(ctx.baseline_r2)
    shutil.copytree(ctx.baseline_github, ctx.baseline_r2, symlinks=True)
    config_path = ctx.baseline_r2 / "config.json"
    config = json.loads(config_path.read_text(encoding="utf-8"))
    config["cloudflare"] = {
        "enabled": True,
        "endpoint": f"https://{mock.R2_BASE_HOST}",
        "bucket": mock.R2_BUCKET,
        "public_base_url": "https://img.benchmark.invalid",
    }
    write_secure(config_path, json.dumps(config, indent=2) + "\n")
    credentials = {
        "version": 1,
        "access_key_id": FAKE_R2_ACCESS_KEY,
        "secret_access_key": FAKE_R2_SECRET_KEY,
    }
    cred_dir = ctx.baseline_r2 / "cloudflare"
    cred_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    write_secure(cred_dir / "credentials.json", json.dumps(credentials) + "\n")


def setup_picgo_templates(ctx: Context) -> None:
    github_config = {
        "picBed": {
            "uploader": "github",
            "current": "github",
            "github": {
                "repo": f"{OWNER}/{REPO}",
                "branch": BRANCH,
                "token": FAKE_GITHUB_TOKEN,
                "path": "picgo/",
            },
        },
        "picgoPlugins": {},
    }
    for directory in (ctx.picgo_github_template, ctx.startup_config):
        if directory.exists():
            shutil.rmtree(directory)
        directory.mkdir()
        (directory / "package.json").write_text(
            json.dumps({"name": "picgo-plugins", "private": True}) + "\n", encoding="utf-8",
        )
        (directory / "config.json").write_text(json.dumps(github_config, indent=2) + "\n", encoding="utf-8")
    if ctx.picgo_r2_template.exists():
        shutil.rmtree(ctx.picgo_r2_template)
    ctx.picgo_r2_template.mkdir()
    (ctx.picgo_r2_template / "package.json").write_text(
        json.dumps({
            "name": "picgo-plugins",
            "private": True,
            "dependencies": {R2_PLUGIN_NAME: R2_PLUGIN_VERSION},
        }) + "\n",
        encoding="utf-8",
    )
    r2_config = {
        "picBed": {
            "uploader": "cloudflare-r2",
            "current": "cloudflare-r2",
            "cloudflare-r2": {
                "accountId": mock.R2_ACCOUNT,
                "accessKeyId": FAKE_R2_ACCESS_KEY,
                "secretAccessKey": FAKE_R2_SECRET_KEY,
                "bucket": mock.R2_BUCKET,
                "path": "picgo/",
                "customDomain": "https://img.benchmark.invalid",
            },
        },
        "picgoPlugins": {R2_PLUGIN_NAME: True},
    }
    (ctx.picgo_r2_template / "config.json").write_text(json.dumps(r2_config, indent=2) + "\n", encoding="utf-8")


def fresh_copy(source: Path, destination: Path) -> Path:
    if destination.exists():
        shutil.rmtree(destination)
    destination.parent.mkdir(parents=True, exist_ok=True)
    shutil.copytree(source, destination, symlinks=True)
    return destination


def fresh_picgo_config(ctx: Context, use_r2: bool, destination: Path) -> Path:
    template = ctx.picgo_r2_template if use_r2 else ctx.picgo_github_template
    fresh_copy(template, destination)
    if use_r2:
        if not ctx.plugin_nm:
            raise RunnerError("R2 plugin is not available")
        link = destination / "node_modules"
        if link.is_symlink() or link.exists():
            link.unlink() if link.is_symlink() else shutil.rmtree(link)
        os.symlink(ctx.plugin_nm, link)
    return destination / "config.json"


def fixture_subset(ctx: Context, count: int) -> list[dict]:
    return ctx.fixtures[:count]


def verify_tree_contains(ctx: Context, fixtures: list[dict]) -> None:
    head = ctx.state.store.get_ref(BRANCH)
    if not head:
        raise RunnerError("mock branch is missing after upload")
    entries = ctx.state.store.flatten_tree(ctx.state.store.commit_tree(head))
    blob_shas = {entry["sha"] for entry in entries if entry["type"] == "blob"}
    missing = {item["git_blob_sha"] for item in fixtures} - blob_shas
    if missing:
        raise RunnerError(f"uploaded tree is missing {len(missing)} fixture blob(s)")
    if not any(entry["path"].startswith(".touko/") for entry in entries):
        raise RunnerError("uploaded tree has no .touko metadata")


def verify_s3_contains(ctx: Context, fixtures: list[dict]) -> None:
    with ctx.state.lock:
        stored = {item.get("sha256") for item in ctx.state.s3_objects.values()}
    missing = {item["sha256"] for item in fixtures} - stored
    if missing:
        raise RunnerError(f"R2 mock is missing {len(missing)} uploaded fixture digest(s)")


def check_no_server_errors(ctx: Context) -> None:
    if ctx.state.exceptions:
        raise RunnerError("mock server exceptions: " + "; ".join(ctx.state.exceptions[-3:]))
    with ctx.state.lock:
        bad = {status: count for status, count in ctx.state.stats["statuses"].items() if int(status) >= 500}
    if bad:
        raise RunnerError(f"mock server returned 5xx statuses: {bad}")


def reset_mock(ctx: Context, latency_ms: float) -> None:
    ctx.state.reset_run(latency_ms, reset_remote=True)


def run_picgo_startup(ctx: Context, rep: int, warmup: bool) -> dict:
    started = time.perf_counter()
    proc = run_command(
        [ctx.picgo_bin, "-c", str(ctx.startup_config / "config.json"), "--version"],
        dict(ctx.base_env), timeout=60,
    )
    elapsed = time.perf_counter() - started
    if proc.returncode != 0 or PICGO_VERSION not in proc.stdout.decode("utf-8", "replace"):
        raise RunnerError(f"picgo --version failed: {proc.stdout!r} {proc.stderr!r}")
    return {"total_ms": round(elapsed * 1000.0, 3), "ok": True}


def run_touko_startup(ctx: Context, rep: int, warmup: bool) -> dict:
    started = time.perf_counter()
    proc = run_command([ctx.binary, "--version"], dict(ctx.base_env), timeout=60)
    elapsed = time.perf_counter() - started
    if proc.returncode != 0 or "touko" not in proc.stdout.decode("utf-8", "replace").lower():
        raise RunnerError(f"touko --version failed: {proc.stdout!r} {proc.stderr!r}")
    return {"total_ms": round(elapsed * 1000.0, 3), "ok": True}


def run_picgo_upload(ctx: Context, path: str, count: int, rep_dir: Path, rep: int, latency_ms: float, warmup: bool) -> dict:
    fixtures = fixture_subset(ctx, count)
    reset_mock(ctx, latency_ms)
    use_r2 = path == "r2"
    config = fresh_picgo_config(ctx, use_r2, rep_dir / f"picgo-{path}-{rep:03d}")
    command = [
        ctx.picgo_bin, "-c", str(config), "upload", "--format", "json",
        "--uploader", "cloudflare-r2" if use_r2 else "github",
        *[item["path"] for item in fixtures],
    ]
    started = time.perf_counter()
    proc = run_command(command, dict(ctx.base_env), timeout=180)
    elapsed = time.perf_counter() - started
    if proc.returncode != 0:
        raise RunnerError(
            f"picgo {path} upload failed (exit {proc.returncode}): "
            f"stdout={proc.stdout.decode('utf-8', 'replace')[-MAX_SAMPLE_STDERR:]} "
            f"stderr={proc.stderr.decode('utf-8', 'replace')[-MAX_SAMPLE_STDERR:]}"
        )
    output = parse_json_output(proc, f"picgo {path} upload")
    if not isinstance(output, list) or len(output) != count:
        raise RunnerError(f"picgo {path} upload returned {output!r}")
    if any(not isinstance(item, dict) or not item.get("imgUrl") for item in output):
        raise RunnerError(f"picgo {path} upload result lacks imgUrl: {output!r}")
    check_no_server_errors(ctx)
    snapshot = ctx.state.snapshot_stats()
    if use_r2:
        if snapshot["s3_puts"] != count:
            raise RunnerError(f"PicGo R2 expected {count} PUTs, saw {snapshot['s3_puts']}")
        if snapshot["error_responses"] != 0:
            raise RunnerError(f"PicGo R2 saw unexpected error responses: {snapshot['statuses']}")
        verify_s3_contains(ctx, fixtures)
    else:
        if snapshot["github_contents_puts"] != count:
            raise RunnerError(f"PicGo GitHub expected {count} contents PUTs, saw {snapshot['github_contents_puts']}")
        if snapshot["error_responses"] != 0:
            raise RunnerError(f"PicGo GitHub saw unexpected error responses: {snapshot['statuses']}")
        verify_tree_contains(ctx, fixtures)
    return {"rep": rep, "total_ms": round(elapsed * 1000.0, 3), "ok": True, "mock": snapshot, "warmup": warmup}


def run_touko_upload(ctx: Context, path: str, count: int, rep_dir: Path, rep: int, latency_ms: float, warmup: bool) -> dict:
    fixtures = fixture_subset(ctx, count)
    reset_mock(ctx, latency_ms)
    baseline = ctx.baseline_r2 if path == "r2" else ctx.baseline_github
    state_dir = fresh_copy(baseline, rep_dir / f"touko-{path}-{rep:03d}")
    env = dict(ctx.base_env)
    image_paths = [item["path"] for item in fixtures]
    add_command = [ctx.binary, "--state-dir", str(state_dir), "add", *image_paths, "--namespace", "bench", "--json"]
    add_start = time.perf_counter()
    add_proc = run_command(add_command, env, timeout=180)
    add_seconds = time.perf_counter() - add_start
    if add_proc.returncode != 0:
        raise RunnerError(
            f"touko add failed (exit {add_proc.returncode}): "
            f"{add_proc.stderr.decode('utf-8', 'replace')[-MAX_SAMPLE_STDERR:]}"
        )
    parse_json_output(add_proc, "touko add")
    commit_command = [
        ctx.binary, "--state-dir", str(state_dir), "commit", "-m",
        f"benchmark: upload {count} image(s) via {path}", "--json",
    ]
    commit_start = time.perf_counter()
    commit_proc = run_command(commit_command, env, timeout=240)
    commit_seconds = time.perf_counter() - commit_start
    if commit_proc.returncode != 0:
        raise RunnerError(
            f"touko commit failed (exit {commit_proc.returncode}): "
            f"stdout={commit_proc.stdout.decode('utf-8', 'replace')[-MAX_SAMPLE_STDERR:]} "
            f"stderr={commit_proc.stderr.decode('utf-8', 'replace')[-MAX_SAMPLE_STDERR:]}"
        )
    result = parse_json_output(commit_proc, "touko commit")
    if not isinstance(result, dict):
        raise RunnerError(f"touko commit returned unexpected JSON: {result!r}")
    head = result.get("head", "")
    current = ctx.state.store.get_ref(BRANCH)
    if len(head) != 40 or head != current:
        raise RunnerError(f"touko commit head {head!r} does not match mock branch {current!r}")
    check_no_server_errors(ctx)
    snapshot = ctx.state.snapshot_stats()
    verify_tree_contains(ctx, fixtures)
    cloudflare = result.get("cloudflare")
    if path == "r2":
        if not isinstance(cloudflare, dict):
            raise RunnerError(f"touko R2 commit returned no cloudflare result: {result!r}")
        if cloudflare.get("status") != "synced" or cloudflare.get("failed", 1) != 0 or cloudflare.get("pending", 1) != 0:
            raise RunnerError(f"touko R2 commit did not sync cleanly: {cloudflare!r}")
        if snapshot["s3_puts"] != count:
            raise RunnerError(f"TOUKO R2 expected {count} S3 PUTs, saw {snapshot['s3_puts']}")
        verify_s3_contains(ctx, fixtures)
    else:
        if cloudflare is not None:
            raise RunnerError(f"touko GitHub-only commit unexpectedly returned cloudflare: {cloudflare!r}")
        if snapshot["github_contents_puts"] != 0:
            raise RunnerError("TOUKO GitHub path unexpectedly used the Contents API")
    return {
        "rep": rep,
        "total_ms": round((add_seconds + commit_seconds) * 1000.0, 3),
        "add_ms": round(add_seconds * 1000.0, 3),
        "commit_ms": round(commit_seconds * 1000.0, 3),
        "ok": True,
        "mock": snapshot,
        "warmup": warmup,
    }


def measure_pair(ctx: Context, providers: dict, latency_ms: float, repeat: int, warmup: int, base_dir: Path, key: str) -> dict:
    collected: dict[str, list[dict]] = {name: [] for name in providers}
    names = list(providers)
    for iteration in range(warmup + repeat):
        is_warmup = iteration < warmup
        rep = iteration - warmup + 1
        order = names if iteration % 2 == 0 else list(reversed(names))
        for name in order:
            rep_dir = base_dir / f"{key}-lat{latency_ms:g}-{name}-{iteration:03d}"
            rep_dir.mkdir(parents=True, exist_ok=True)
            sample = providers[name](rep_dir, rep, latency_ms, is_warmup)
            if not is_warmup:
                collected[name].append(sample)
    return collected


def provider_result(tool: str, description: str, samples: list[dict], extra_fields: tuple[str, ...] = ()) -> dict:
    summary = {"total_ms": stats.summarize([sample["total_ms"] for sample in samples])}
    for field in extra_fields:
        values = [sample[field] for sample in samples if field in sample]
        if values:
            summary[field] = stats.summarize(values)
    return {
        "tool": tool,
        "description": description,
        "samples": samples,
        "summary": summary,
        "mock_summary": stats.mock_summary(samples),
    }


def node_version() -> str:
    node = shutil.which("node")
    if not node:
        return "missing"
    env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": os.environ.get("HOME", "/tmp"), "TMPDIR": os.environ.get("TMPDIR", "/tmp")}
    proc = run_command([node, "--version"], env, timeout=15)
    return proc.stdout.decode("utf-8", "replace").strip() if proc.returncode == 0 else "unknown"


def environment_metadata() -> dict:
    cpu = ""
    try:
        with open("/proc/cpuinfo", encoding="utf-8") as handle:
            for line in handle:
                if line.startswith("model name"):
                    cpu = line.split(":", 1)[1].strip()
                    break
    except OSError:
        pass
    return {
        "platform": platform.platform(),
        "machine": platform.machine(),
        "processor": cpu,
        "python": platform.python_version(),
        "node": node_version(),
        "kernel": platform.release(),
    }


def binary_version(binary: str, env: dict) -> str:
    proc = run_command([binary, "--version"], env, timeout=30)
    return proc.stdout.decode("utf-8", "replace").strip() if proc.returncode == 0 else "unknown"


def build_result_shell(plan: dict, ctx: Context, r2_available: bool, version: str) -> dict:
    return {
        "schema": "picgo-benchmark-v1",
        "generated_at": utc_now(),
        "touko_binary": {**plan["binary"], "version_output": version},
        "picgo": {
            "package": "picgo",
            "version": plan["node"]["picgo_version"],
            "bin": plan["node"]["picgo_bin"],
            "r2_plugin": {
                "package": plan["node"]["plugin_name"],
                "version": plan["node"]["plugin_version"],
                "available": r2_available,
                "reason": plan["node"].get("r2_reason"),
                "note": "third-party plugin; R2-only upload, not part of PicGo Core 3.3.4",
            },
        },
        "environment": environment_metadata(),
        "isolation": {
            "network_namespace": "unshare -Urnm (user + mount + network); only 127.0.0.1 loopback is up",
            "name_resolution": "/etc/hosts and /etc/nsswitch.conf bind-mounted from temporary files inside the namespace; host files untouched",
            "ca": "temporary CA/server certificate trusted via SSL_CERT_FILE, NODE_EXTRA_CA_CERTS and a namespace-private bind mount of the CA bundle; host trust store untouched",
            "state": "isolated HOME/TMPDIR/XDG/Git config; TOUKO --state-dir explicit; fake tokens/keys only",
            "wan": "no route to WAN inside the network namespace",
        },
        "simulated_delay": {
            "meaning": "artificial fixed sleep added per HTTP request in the local mock server before responding; not measured WAN latency",
            "latencies_ms": plan["latencies_ms"],
            "transport": "real loopback TCP + TLS; no bandwidth throttling",
        },
        "percentile_method": "linear interpolation between closest ranks: position=(n-1)*p",
        "fixtures": {
            "generator": f"existing scripts/benchmark_fixtures.py make_png (deterministic 8-bit RGB PNG, {plan['image_width']}x{plan['image_height']}, seed {plan['image_seed']})",
            "total_bytes_all": sum(item["bytes"] for item in ctx.fixtures),
            "images": [{key: item[key] for key in ("name", "bytes", "sha256", "git_blob_sha")} for item in ctx.fixtures],
        },
        "parameters": {
            "repeat": plan["repeat"],
            "warmup": plan["warmup"],
            "counts": plan["counts"],
            "latencies_ms": plan["latencies_ms"],
            "r2_enabled": r2_available,
            "verification": "every run validated by CLI exit/output, mock request counts, uploaded Git tree blobs and/or R2 object SHA-256",
        },
        "rerun": {
            "command": "python3 scripts/picgo_benchmark.py --binary /absolute/path/to/bin/touko --picgo-dir /path/to/isolated/node_modules --repeat 3 --latencies 0,50 --output /tmp/touko-picgo.json",
            "workspace": "ROOT is retained; results are ROOT/benchmark.json; --output copies the saved sample",
            "picgo_setup": "install once outside the benchmark: npm install --prefix /tmp/picgo-bench-env --no-save picgo@3.3.4 @tianlelyd/picgo-plugin-cloudflare-r2@1.0.1",
        },
        "scenarios": {},
        "limitations": [
            "All remote endpoints are local mock servers inside an isolated loopback-only namespace; absolute times are not WAN/GitHub/R2 timings.",
            "A fixed per-request delay is simulated by sleeping in the mock; it does not model bandwidth, TCP loss, congestion or server processing.",
            "PicGo Core 3.3.4 has no built-in R2 uploader; R2 PicGo numbers use the third-party @tianlelyd/picgo-plugin-cloudflare-r2 1.0.1 S3 plugin and upload to R2 only.",
            "TOUKO's R2 path is a full add+commit: GitHub publication plus R2 mirror PUTs, so it is not an R2-only comparison against the PicGo plugin.",
            "PicGo GitHub uploads use one Contents API PUT (and one commit) per image; TOUKO stages and publishes one Git commit with parallel blob uploads.",
            "TOUKO timings are two CLI process launches (add then commit); PicGo timings are one CLI process launch; startup overhead is included and add/commit are also reported separately.",
            "Fixtures reuse the repository's deterministic 256x192 PNG generator (~1.6 KB each); real images may have larger bodies and different compression.",
            "Host page cache is warm; no cache dropping, CPU pinning or statistical confidence interval is applied; percentiles over a small sample are descriptive.",
        ],
    }


def run_inside(plan_path: Path) -> int:
    plan = json.loads(plan_path.read_text(encoding="utf-8"))
    root = Path(plan["root"])
    state = mock.MockState(
        mock.GitStore(Path(plan["remote_repo"])),
        plan["initial_commit"],
        BRANCH,
        git_project_root=str(Path(plan["remote_repo"]).parent.parent),
        git_backend=plan.get("git_http_backend"),
    )
    server, thread = mock.start_server(state, Path(plan["server_cert"]), Path(plan["server_key"]), "127.0.0.1", 443)
    ctx = Context(plan, state)
    try:
        print("[setup] TOUKO baseline (repo use -> init -> sync through local loopback)", flush=True)
        baseline_head = setup_touko_baseline(ctx)
        print(f"[setup] baseline head {baseline_head}", flush=True)
        r2_available = bool(plan["node"]["r2_available"])
        if r2_available:
            setup_r2_baseline(ctx)
        elif plan["no_r2"]:
            print("[setup] R2 scenarios disabled by --no-r2", flush=True)
        else:
            print(f"[setup] R2 scenarios skipped: {plan['node'].get('r2_reason')}", flush=True)
        setup_picgo_templates(ctx)
        results = build_result_shell(plan, ctx, r2_available, binary_version(ctx.binary, dict(ctx.base_env)))

        print("[measure] CLI startup", flush=True)
        startup_samples = measure_pair(
            ctx,
            {
                "picgo": lambda rep_dir, rep, latency, warmup: run_picgo_startup(ctx, rep, warmup),
                "touko": lambda rep_dir, rep, latency, warmup: run_touko_startup(ctx, rep, warmup),
            },
            0.0, plan["repeat"], plan["warmup"], root / "runs" / "startup", "startup",
        )
        results["scenarios"]["startup"] = {
            "description": "process spawn to exit for `picgo --version` vs `touko --version` (isolated HOME)",
            "providers": {
                "picgo": provider_result("picgo", "picgo --version", startup_samples["picgo"]),
                "touko": provider_result("touko", "touko --version", startup_samples["touko"]),
            },
        }

        upload_paths = ["github"] + (["r2"] if r2_available else [])
        descriptions = {
            "github_picgo": "PicGo Core 3.3.4 built-in GitHub uploader: one CLI invocation, sequential Contents API PUT per image",
            "github_touko": "TOUKO production binary: `add IMAGES... --json` then `commit -m ... --json`; one Git commit with parallel blob uploads",
            "r2_picgo": "PicGo Core 3.3.4 + third-party @tianlelyd/picgo-plugin-cloudflare-r2 1.0.1: one CLI invocation, R2 S3 PUTs only (no Git commit)",
            "r2_touko": "TOUKO production binary with Cloudflare mirror enabled: `add` then `commit` publishes GitHub commit and mirrors images to R2",
        }
        for path in upload_paths:
            for count in plan["counts"]:
                scenario_key = f"{path}_upload_{count}"
                scenario = {
                    "description": f"upload {count} synthetic PNG image(s); same files across tools",
                    "images_per_upload": count,
                    "bytes_per_upload": sum(item["bytes"] for item in fixture_subset(ctx, count)),
                    "latency_cases": {},
                }
                for latency in plan["latencies_ms"]:
                    print(f"[measure] {path} upload {count} image(s), simulated delay {latency:g} ms/request", flush=True)
                    providers = {
                        "picgo": lambda rep_dir, rep, lat, warmup, c=count, p=path: run_picgo_upload(ctx, p, c, rep_dir, rep, lat, warmup),
                        "touko": lambda rep_dir, rep, lat, warmup, c=count, p=path: run_touko_upload(ctx, p, c, rep_dir, rep, lat, warmup),
                    }
                    samples = measure_pair(
                        ctx, providers, latency, plan["repeat"], plan["warmup"],
                        root / "runs" / scenario_key, f"{path}{count}",
                    )
                    scenario["latency_cases"][f"{latency:g}"] = {
                        "latency_ms": latency,
                        "providers": {
                            "picgo": provider_result("picgo", descriptions[f"{path}_picgo"], samples["picgo"]),
                            "touko": provider_result(
                                "touko", descriptions[f"{path}_touko"], samples["touko"],
                                extra_fields=("add_ms", "commit_ms"),
                            ),
                        },
                    }
                results["scenarios"][scenario_key] = scenario

        output = root / "benchmark.json"
        output.write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")
        if plan.get("output"):
            destination = Path(plan["output"])
            destination.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(output, destination)
            print(f"[result] Sample copied to {destination}", flush=True)
        print_summary(results)
        print(f"[result] Manifest: {output}", flush=True)
        print(f"[result] Workspace retained at {root}", flush=True)
        return 0
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)


def format_provider_line(label: str, result: dict) -> str:
    summary = result["summary"]
    total = summary["total_ms"]
    text = (
        f"{label}: p50={total['p50_ms']:.1f}ms p90={total['p90_ms']:.1f}ms "
        f"p95={total['p95_ms']:.1f}ms min={total['min_ms']:.1f}ms max={total['max_ms']:.1f}ms"
    )
    if "add_ms" in summary and "commit_ms" in summary:
        text += f" (add p50={summary['add_ms']['p50_ms']:.1f}ms, commit p50={summary['commit_ms']['p50_ms']:.1f}ms)"
    mock_summary = result.get("mock_summary", {})
    requests = mock_summary.get("requests", {})
    if requests.get("p50") is not None:
        text += f" [requests p50={requests['p50']:.0f}, max inflight={mock_summary.get('max_inflight', {}).get('max', 0):.0f}]"
    return text


def print_summary(results: dict) -> None:
    print("\n=== Summary (local loopback mock; simulated delays labelled per case) ===", flush=True)
    startup = results["scenarios"]["startup"]["providers"]
    print(f"[startup] {format_provider_line('picgo', startup['picgo'])}", flush=True)
    print(f"[startup] {format_provider_line('touko', startup['touko'])}", flush=True)
    for name, scenario in results["scenarios"].items():
        if name == "startup":
            continue
        for latency_key, case in scenario["latency_cases"].items():
            providers = case["providers"]
            print(f"[{name} simulated-delay={latency_key}ms/request] {format_provider_line('picgo', providers['picgo'])}", flush=True)
            print(f"[{name} simulated-delay={latency_key}ms/request] {format_provider_line('touko', providers['touko'])}", flush=True)

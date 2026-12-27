#!/usr/bin/env python3
"""Isolated local-loopback PicGo Core 3.3.4 vs TOUKO upload benchmark.

Measures CLI startup and 1/10-image GitHub and R2 uploads with real production
CLIs against an in-process TLS mock (GitHub Git Data/Contents API, Git smart
HTTP via git-http-backend, and minimal S3 for R2). Timed operations never retry
and are never treated as WAN measurements.

Isolation: the benchmark re-executes itself under ``unshare -Urnm`` with only
loopback up. ``/etc/hosts``, ``/etc/nsswitch.conf`` and the TLS CA bundle path
are bind-mounted from temporary files inside the mount namespace; host files
and user state are never modified. Children get an isolated HOME/TMPDIR/XDG/Git
environment, explicit TOUKO --state-dir, fake tokens/R2 keys, and a temporary CA
trusted through SSL_CERT_FILE / NODE_EXTRA_CA_CERTS. No npm install runs.

Simulated delay: ``--latencies`` values are artificial fixed milliseconds of
sleep per HTTP request inside the mock; every result labels the delay.

Usage (rerun against a candidate binary):
  python3 scripts/picgo_benchmark.py --binary /path/to/bin/touko \\
    --picgo-dir /tmp/picgo-bench-env/node_modules \\
    --repeat 3 --latencies 0,50 --output /tmp/touko-picgo.json

Install PicGo once outside the benchmark if needed:
  npm install --prefix /tmp/picgo-bench-env --no-save \\
    picgo@3.3.4 @tianlelyd/picgo-plugin-cloudflare-r2@1.0.1

Requires Linux with unshare (user+mount+network namespaces), openssl and git.
Results are written to ROOT/benchmark.json; the workspace is retained.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import shutil
import ssl
import subprocess
import sys
import tempfile
from pathlib import Path

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import picgo_bench_mock as mock  # noqa: E402
from benchmark_core import HEIGHT, SEED, WIDTH  # noqa: E402
from benchmark_fixtures import make_png  # noqa: E402
from picgo_bench_runner import R2_PLUGIN_NAME, R2_PLUGIN_VERSION, RunnerError, run_inside  # noqa: E402

PICGO_VERSION = "3.3.4"
OWNER = "bench"
REPO = "repo"
BRANCH = "main"
DEFAULT_COUNTS = "1,10"
DEFAULT_LATENCIES = "0,50"
DEFAULT_REPEAT = 3
DEFAULT_WARMUP = 1
MAX_STDERR = 1200


class BenchmarkError(RuntimeError):
    pass


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def minimal_env(home: Path, tmpdir: Path, extra: dict | None = None) -> dict:
    home.mkdir(parents=True, exist_ok=True)
    tmpdir.mkdir(parents=True, exist_ok=True)
    env = {
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
        "HOME": str(home),
        "TMPDIR": str(tmpdir),
        "LANG": "C.UTF-8",
        "LC_ALL": "C.UTF-8",
        "TZ": "UTC",
    }
    if extra:
        env.update(extra)
    return env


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
        raise BenchmarkError(f"cannot run {command[0]}: {error}") from error


def require_success(command: list[str], env: dict, label: str, timeout: float = 120.0) -> subprocess.CompletedProcess:
    proc = run_command(command, env, timeout=timeout)
    if proc.returncode != 0:
        stderr = proc.stderr.decode("utf-8", "replace")[-MAX_STDERR:]
        raise BenchmarkError(f"{label} failed (exit {proc.returncode}): {stderr}")
    return proc


def parse_ints(text: str, label: str, minimum: int = 0) -> list[int]:
    try:
        values = [int(item.strip()) for item in text.split(",") if item.strip()]
    except ValueError as error:
        raise BenchmarkError(f"{label} must be comma-separated integers: {text!r}") from error
    if not values or any(value < minimum for value in values):
        raise BenchmarkError(f"{label} values must be >= {minimum}: {text!r}")
    return sorted(set(values))


def parse_floats(text: str, label: str, minimum: float = 0.0) -> list[float]:
    try:
        values = [float(item.strip()) for item in text.split(",") if item.strip()]
    except ValueError as error:
        raise BenchmarkError(f"{label} must be comma-separated numbers: {text!r}") from error
    if not values or any(value < minimum for value in values):
        raise BenchmarkError(f"{label} values must be >= {minimum}: {text!r}")
    return sorted(set(values))


def prepare_root(path: Path) -> Path:
    if path.exists():
        if path.is_symlink() or not path.is_dir():
            raise BenchmarkError(f"--root must be an empty directory, not {path}")
        if any(path.iterdir()):
            raise BenchmarkError(f"--root is not empty: {path}")
    else:
        path.mkdir(parents=True, mode=0o700)
    return path.resolve()


def generate_tls(root: Path) -> tuple[Path, Path, Path]:
    tls = root / "tls"
    tls.mkdir(mode=0o700)
    env = minimal_env(root / "openssl-home", root / "tmp")
    openssl = shutil.which("openssl")
    if not openssl:
        raise BenchmarkError("openssl is required to create the local CA")
    ca_key, ca_cert = tls / "ca.key", tls / "ca.pem"
    server_key, server_csr, server_cert = tls / "server.key", tls / "server.csr", tls / "server.pem"
    ext = tls / "server.ext"
    san = ",".join(
        f"DNS:{name}"
        for name in (
            mock.GITHUB_HOST, mock.GIT_HOST, mock.R2_BASE_HOST, mock.R2_VHOST,
            "img.benchmark.invalid", "benchmark.invalid",
        )
    )
    require_success([
        openssl, "req", "-x509", "-newkey", "rsa:2048", "-nodes",
        "-keyout", str(ca_key), "-out", str(ca_cert), "-days", "2",
        "-subj", "/CN=TOUKO PicGo Benchmark CA",
        "-addext", "basicConstraints=critical,CA:TRUE",
        "-addext", "keyUsage=critical,keyCertSign,cRLSign",
    ], env, "openssl CA generation")
    require_success([
        openssl, "req", "-newkey", "rsa:2048", "-nodes",
        "-keyout", str(server_key), "-out", str(server_csr),
        "-subj", f"/CN={mock.GITHUB_HOST}",
    ], env, "openssl server CSR")
    ext.write_text(
        f"subjectAltName={san}\nbasicConstraints=CA:FALSE\n"
        "keyUsage=digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth\n",
        encoding="utf-8",
    )
    require_success([
        openssl, "x509", "-req", "-in", str(server_csr),
        "-CA", str(ca_cert), "-CAkey", str(ca_key), "-CAcreateserial",
        "-out", str(server_cert), "-days", "2", "-sha256", "-extfile", str(ext),
    ], env, "openssl server certificate")
    for path in (ca_key, server_key):
        path.chmod(0o600)
    return ca_cert, server_cert, server_key


def prepare_ca_bundle(root: Path, ca_cert: Path) -> tuple[str, Path]:
    """Create a namespace-only CA bundle combining the temporary CA and host CAs."""
    candidates = [
        ssl.get_default_verify_paths().cafile,
        ssl.get_default_verify_paths().openssl_cafile,
        "/etc/ssl/certs/ca-certificates.crt",
        "/etc/ssl/cert.pem",
    ]
    target, host_bundle = "", b""
    for candidate in candidates:
        if not candidate:
            continue
        resolved = os.path.realpath(candidate)
        if os.path.isfile(resolved):
            target = resolved
            try:
                host_bundle = Path(resolved).read_bytes()
            except OSError:
                host_bundle = b""
            break
    combined = root / "ca-bundle.pem"
    combined.write_bytes(Path(ca_cert).read_bytes() + b"\n" + host_bundle)
    return target, combined


def find_git_http_backend(root: Path) -> str:
    git = shutil.which("git")
    if not git:
        raise BenchmarkError("git is required on PATH")
    proc = run_command([git, "--exec-path"], minimal_env(root / "git-tool-home", root / "tmp"), timeout=15)
    if proc.returncode != 0:
        raise BenchmarkError("cannot locate git exec-path")
    path = Path(proc.stdout.decode("utf-8", "replace").strip()) / "git-http-backend"
    if not path.is_file():
        raise BenchmarkError(f"git-http-backend not found at {path}")
    return str(path)


def create_fixtures(root: Path, max_count: int) -> list[dict]:
    """Reuse the repository's deterministic PNG generator for the image corpus."""
    directory = root / "inputs"
    directory.mkdir()
    fixtures = []
    seen = set()
    for index in range(1, max_count + 1):
        data = make_png(SEED, index, WIDTH, HEIGHT)
        digest = hashlib.sha256(data).hexdigest()
        if digest in seen:
            raise BenchmarkError("fixture generator produced duplicate image bytes")
        seen.add(digest)
        path = directory / f"bench-{index:06d}.png"
        path.write_bytes(data)
        fixtures.append({
            "name": path.name,
            "path": str(path),
            "bytes": len(data),
            "sha256": digest,
            "git_blob_sha": mock.git_blob_sha(data),
        })
    return fixtures


def init_bare_remote(root: Path) -> tuple[Path, str]:
    remote = root / "remotes" / OWNER / f"{REPO}.git"
    remote.parent.mkdir(parents=True)
    env = minimal_env(root / "git-home", root / "tmp", {
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_CONFIG_GLOBAL": "/dev/null",
        "GIT_AUTHOR_NAME": "TOUKO Benchmark",
        "GIT_AUTHOR_EMAIL": "benchmark@example.invalid",
        "GIT_COMMITTER_NAME": "TOUKO Benchmark",
        "GIT_COMMITTER_EMAIL": "benchmark@example.invalid",
        "GIT_TERMINAL_PROMPT": "0",
    })
    git = shutil.which("git")
    if not git:
        raise BenchmarkError("git is required on PATH")
    require_success([git, "init", "--bare", "--quiet", "--initial-branch", BRANCH, str(remote)], env, "git init remote")
    readme = root / "README.benchmark"
    readme.write_text("TOUKO / PicGo local benchmark remote\n", encoding="utf-8")
    blob = require_success(
        [git, "--git-dir", str(remote), "hash-object", "-w", str(readme)], env, "git hash-object",
    ).stdout.decode("ascii").strip()
    mktree = run_command(
        [git, "--git-dir", str(remote), "mktree"], env,
        input_bytes=f"100644 blob {blob}\tREADME.md\n".encode("ascii"),
    )
    if mktree.returncode != 0:
        raise BenchmarkError(f"git mktree failed: {mktree.stderr.decode('utf-8', 'replace')}")
    tree = mktree.stdout.decode("ascii").strip()
    commit = require_success(
        [git, "--git-dir", str(remote), "commit-tree", tree, "-m", "initial benchmark remote"],
        env, "git commit-tree",
    ).stdout.decode("ascii").strip()
    require_success([git, "--git-dir", str(remote), "update-ref", f"refs/heads/{BRANCH}", commit], env, "git update-ref")
    if len(commit) != 40:
        raise BenchmarkError("initial git commit has an unexpected id")
    return remote, commit


def resolve_node_modules(directory: str) -> Path:
    path = Path(directory).expanduser().resolve()
    if (path / "node_modules" / "picgo").is_dir():
        return path / "node_modules"
    if (path / "picgo" / "package.json").is_file():
        return path
    raise BenchmarkError(f"--picgo-dir must point at node_modules or a prefix containing node_modules: {path}")


def prepare_node_runtime(picgo_dir: str, no_r2: bool) -> dict:
    picgo_nm = resolve_node_modules(picgo_dir)
    package_path = picgo_nm / "picgo" / "package.json"
    if not package_path.is_file():
        raise BenchmarkError(f"PicGo package not found under {picgo_nm}")
    package = json.loads(package_path.read_text(encoding="utf-8"))
    if package.get("version") != PICGO_VERSION:
        raise BenchmarkError(f"PicGo version {package.get('version')} found; {PICGO_VERSION} is required")
    picgo_bin = picgo_nm / "picgo" / "bin" / "picgo"
    if not picgo_bin.is_file():
        raise BenchmarkError(f"PicGo CLI binary not found at {picgo_bin}")
    plugin_nm, plugin_version, r2_reason = None, None, None
    if not no_r2:
        plugin_package = picgo_nm / R2_PLUGIN_NAME / "package.json"
        if plugin_package.is_file():
            plugin_version = json.loads(plugin_package.read_text(encoding="utf-8")).get("version")
            if plugin_version == R2_PLUGIN_VERSION:
                plugin_nm = picgo_nm
            else:
                r2_reason = f"R2 plugin version {plugin_version} found; {R2_PLUGIN_VERSION} is required"
        else:
            r2_reason = f"{R2_PLUGIN_NAME}@{R2_PLUGIN_VERSION} is missing from --picgo-dir"
    return {
        "picgo_bin": str(picgo_bin),
        "picgo_node_modules": str(picgo_nm),
        "picgo_version": package.get("version"),
        "plugin_node_modules": str(plugin_nm) if plugin_nm else None,
        "plugin_version": plugin_version,
        "plugin_name": R2_PLUGIN_NAME,
        "r2_available": plugin_nm is not None,
        "r2_reason": r2_reason,
    }


def host_prepare(arguments) -> tuple[Path, Path]:
    if arguments.root:
        root = prepare_root(Path(arguments.root).expanduser())
    else:
        root = Path(tempfile.mkdtemp(prefix="picgo-benchmark.", dir=os.environ.get("TMPDIR", "/tmp"))).resolve()
        prepare_root(root)
    binary = Path(arguments.binary).expanduser().resolve() if arguments.binary else (REPO_ROOT / "bin" / "touko").resolve()
    if not binary.is_file() or not os.access(binary, os.X_OK):
        raise BenchmarkError(f"TOUKO binary not found or not executable: {binary}")
    if not arguments.picgo_dir:
        raise BenchmarkError(
            "--picgo-dir is required (point at isolated node_modules containing picgo@3.3.4; "
            "add @tianlelyd/picgo-plugin-cloudflare-r2@1.0.1 for R2)"
        )
    counts = parse_ints(arguments.counts, "--counts", minimum=1)
    latencies = parse_floats(arguments.latencies, "--latencies", minimum=0.0)
    if arguments.repeat < 1:
        raise BenchmarkError("--repeat must be at least 1")
    if arguments.warmup < 0:
        raise BenchmarkError("--warmup must not be negative")
    (root / "tmp").mkdir(mode=0o700)
    print(f"[workspace] {root}", flush=True)
    print("[setup] fixtures + TLS + bare remote", flush=True)
    fixtures = create_fixtures(root, max(counts))
    ca_cert, server_cert, server_key = generate_tls(root)
    remote, initial_commit = init_bare_remote(root)
    hosts = root / "hosts"
    hosts.write_text(
        f"127.0.0.1 {mock.GITHUB_HOST}\n127.0.0.1 {mock.GIT_HOST}\n"
        f"127.0.0.1 {mock.R2_BASE_HOST}\n127.0.0.1 {mock.R2_VHOST}\n"
        "127.0.0.1 img.benchmark.invalid\n",
        encoding="utf-8",
    )
    nsswitch = root / "nsswitch.conf"
    nsswitch.write_text("hosts: files\n", encoding="utf-8")
    ca_bundle_target, ca_bundle = prepare_ca_bundle(root, ca_cert)
    git_http_backend = find_git_http_backend(root)
    node_info = prepare_node_runtime(arguments.picgo_dir, arguments.no_r2)
    plan = {
        "schema": "picgo-benchmark-plan-v1",
        "root": str(root),
        "binary": {"path": str(binary), "sha256": sha256_file(binary), "bytes": binary.stat().st_size},
        "fixtures": fixtures,
        "image_width": WIDTH,
        "image_height": HEIGHT,
        "image_seed": SEED,
        "counts": counts,
        "latencies_ms": latencies,
        "repeat": arguments.repeat,
        "warmup": arguments.warmup,
        "ca_cert": str(ca_cert),
        "server_cert": str(server_cert),
        "server_key": str(server_key),
        "ca_bundle_target": ca_bundle_target,
        "ca_bundle": str(ca_bundle),
        "remote_repo": str(remote),
        "git_http_backend": git_http_backend,
        "initial_commit": initial_commit,
        "hosts": str(hosts),
        "nsswitch": str(nsswitch),
        "node": node_info,
        "no_r2": bool(arguments.no_r2),
        "output": str(Path(arguments.output).expanduser().resolve()) if arguments.output else None,
    }
    plan_path = root / "plan.json"
    plan_path.write_text(json.dumps(plan, indent=2) + "\n", encoding="utf-8")
    return root, plan_path


def enter_isolation_and_run(root: Path, plan_path: Path) -> int:
    unshare = shutil.which("unshare")
    if not unshare:
        raise BenchmarkError("unshare is required to isolate the benchmark network namespace")
    plan = json.loads(plan_path.read_text(encoding="utf-8"))
    ca_target = plan.get("ca_bundle_target") or ""
    ca_bundle = plan.get("ca_bundle") or ""
    shell = (
        'ip link set lo up && '
        'mount --bind "$1" /etc/hosts && '
        'mount --bind "$2" /etc/nsswitch.conf && '
        'if [ -n "$6" ] && [ -f "$6" ]; then mount --bind "$7" "$6"; fi && '
        'exec "$3" "$4" --inside-run "$5"'
    )
    command = [
        unshare, "-Urnm", "--", "sh", "-c", shell,
        "sh", str(root / "hosts"), str(root / "nsswitch.conf"),
        sys.executable, str(Path(__file__).resolve()), str(plan_path), ca_target, ca_bundle,
    ]
    env = minimal_env(root / "host-home", root / "tmp", {"PYTHONDONTWRITEBYTECODE": "1"})
    proc = subprocess.run(command, env=env)
    if proc.returncode != 0:
        raise BenchmarkError(f"isolated benchmark failed with exit code {proc.returncode}; workspace retained at {root}")
    return proc.returncode


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(
        description="Isolated local-loopback PicGo Core 3.3.4 vs TOUKO upload benchmark",
        epilog=(
            "Example: python3 scripts/picgo_benchmark.py --binary ./bin/touko "
            "--picgo-dir /tmp/picgo-bench-env/node_modules --repeat 3 --latencies 0,50 "
            "--output /tmp/touko-picgo.json"
        ),
    )
    parser.add_argument("--root", default=None, help="Empty workspace directory; default creates a fresh temp dir")
    parser.add_argument("--binary", default=None, help="TOUKO production binary (default: <repo>/bin/touko)")
    parser.add_argument("--picgo-dir", default=None, help="Isolated node_modules (or its parent) containing picgo@3.3.4")
    parser.add_argument("--repeat", type=int, default=DEFAULT_REPEAT, help=f"Measured samples per cell (default {DEFAULT_REPEAT})")
    parser.add_argument("--warmup", type=int, default=DEFAULT_WARMUP, help=f"Untimed warm-up runs per cell (default {DEFAULT_WARMUP})")
    parser.add_argument("--counts", default=DEFAULT_COUNTS, help=f"Image counts to upload (default {DEFAULT_COUNTS})")
    parser.add_argument("--latencies", default=DEFAULT_LATENCIES, help=f"Simulated ms/request delays (default {DEFAULT_LATENCIES})")
    parser.add_argument("--no-r2", action="store_true", help="Skip the R2 paths")
    parser.add_argument("--output", default=None, help="Optional extra path to copy the benchmark JSON sample")
    parser.add_argument("--inside-run", default=None, help=argparse.SUPPRESS)
    arguments = parser.parse_args(argv)
    try:
        if arguments.inside_run:
            return run_inside(Path(arguments.inside_run))
        root, plan_path = host_prepare(arguments)
        return enter_isolation_and_run(root, plan_path)
    except (BenchmarkError, RunnerError) as error:
        print(f"benchmark failed: {error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))

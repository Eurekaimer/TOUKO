#!/usr/bin/env python3
"""Build, Git, state and runner helpers for the upload benchmark."""

import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import time
from datetime import datetime, timezone

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "benchmark-upload-go"))
import instrument  # noqa: E402  (local benchmark module next to this script)
sys.path.pop(0)

from benchmark_upload_core import normalise_record
from benchmark_upload_stats import fmt

def die(message):
    raise SystemExit(message)


def configured_workspace():
    home = os.environ.get("TOUKO_HOME")
    if not home:
        base = os.environ.get("XDG_DATA_HOME") or os.path.expanduser("~/.local/share")
        home = os.path.join(base, "touko")
    path = os.path.join(os.path.expanduser(home), "config.json")
    try:
        with open(path, encoding="utf-8") as handle:
            config = json.load(handle)
    except FileNotFoundError:
        return {}
    except (OSError, ValueError) as error:
        die(f"cannot inspect default TOUKO workspace config: {error}")
    if not isinstance(config, dict):
        die("default TOUKO workspace config is not an object")
    return config


def utc_stamp():
    return datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")


def key_values(values, what):
    result = {}
    for value in values:
        if "=" not in value:
            die(f"{what} must be LABEL=VALUE, got {value!r}")
        label, path = value.split("=", 1)
        label = label.strip().lower()
        if not label or not path:
            die(f"{what} must be LABEL=VALUE, got {value!r}")
        if label in result:
            die(f"duplicate {what} label {label!r}")
        result[label] = os.path.abspath(os.path.expanduser(path))
    return result


def file_sha256(path):
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def git_head(path):
    try:
        proc = subprocess.run(
            ["git", "-C", path, "rev-parse", "HEAD"],
            capture_output=True,
            text=True,
            timeout=30,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if proc.returncode != 0:
        return None
    return proc.stdout.strip() or None


def binary_build_info(binary):
    try:
        proc = subprocess.run(
            ["go", "version", "-m", binary],
            capture_output=True,
            text=True,
            timeout=30,
        )
    except (OSError, subprocess.SubprocessError):
        return {}
    if proc.returncode != 0:
        return {}
    info = {}
    for line in proc.stdout.splitlines():
        parts = line.strip().split("\t")
        if len(parts) >= 2 and parts[0] == "build" and "=" in parts[1]:
            key, value = parts[1].split("=", 1)
            info[key] = value
    return info


def source_dirty(source):
    try:
        proc = subprocess.run(
            ["git", "-C", source, "status", "--porcelain", "--untracked-files=no"],
            capture_output=True,
            text=True,
            timeout=30,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if proc.returncode != 0:
        return None
    return bool(proc.stdout.strip())


def go_directive(source):
    try:
        with open(os.path.join(source, "go.mod"), encoding="utf-8") as handle:
            for line in handle:
                match = re.match(r"^go\s+(\S+)\s*$", line.strip())
                if match:
                    return match.group(1)
    except OSError:
        pass
    return "1.27.1"


def command_env():
    env = os.environ.copy()
    env.pop("TOUKO_HOME", None)
    return env


def run_checked(command, env, timeout, label, cwd=None):
    try:
        proc = subprocess.run(
            command,
            capture_output=True,
            text=True,
            timeout=timeout,
            env=env,
            cwd=cwd,
        )
    except subprocess.TimeoutExpired:
        die(f"{label} timed out after {timeout}s")
    except OSError as error:
        die(f"{label} could not start: {error}")
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout or "").strip()
        die(f"{label} failed (exit {proc.returncode}): {detail[:2000]}")
    return proc


def gh_api(args, timeout=120, check=True):
    command = ["gh", "api", *args]
    try:
        proc = subprocess.run(command, capture_output=True, text=True, timeout=timeout)
    except FileNotFoundError:
        die("gh is required to create isolated benchmark branches")
    except subprocess.TimeoutExpired:
        die("gh api timed out")
    if check and proc.returncode != 0:
        return proc, False
    return proc, proc.returncode == 0


def repo_default_branch(repo, create_repo, timeout):
    proc, ok = gh_api([f"repos/{repo}", "--jq", ".default_branch"], timeout=timeout, check=False)
    if ok and proc.stdout.strip():
        return proc.stdout.strip()
    if not create_repo:
        fail = (proc.stderr or proc.stdout or "").strip()
        die(
            f"cannot read repository {repo} (or it has no commits); "
            f"create it with a README or pass --create-repo: {fail[:500]}"
        )
    create = subprocess.run(
        ["gh", "repo", "create", repo, "--private", "--add-readme"],
        capture_output=True,
        text=True,
        timeout=timeout,
    )
    if create.returncode != 0:
        die(f"gh repo create {repo} failed: {(create.stderr or create.stdout).strip()[:1000]}")
    for _ in range(10):
        time.sleep(1)
        proc, ok = gh_api([f"repos/{repo}", "--jq", ".default_branch"], timeout=timeout, check=False)
        if ok and proc.stdout.strip():
            return proc.stdout.strip()
    die(f"repository {repo} was created but its default branch is not readable")


def ensure_private_repo(repo, timeout):
    proc, ok = gh_api([f"repos/{repo}", "--jq", ".private"], timeout=timeout, check=False)
    if not ok:
        detail = (proc.stderr or proc.stdout or "").strip()
        die(f"cannot read repository visibility for {repo}: {detail[:500]}")
    if proc.stdout.strip().lower() != "true":
        die(
            f"repository {repo} is not private; the image corpus contains private screenshots "
            "and must not be published"
        )


def ensure_clean_base(repo, base, timeout):
    """Refuse to fork benchmark branches from a gallery that already has assets."""
    proc, ok = gh_api(
        [f"repos/{repo}/contents/.touko/repository.json?ref={base}"],
        timeout=timeout,
        check=False,
    )
    if ok:
        die(
            f"base branch {base!r} already contains .touko/repository.json; "
            "use an empty repository or a clean base branch"
        )
    detail = (proc.stderr or proc.stdout or "").strip()
    if "Not Found" not in detail and "404" not in detail:
        die(f"cannot verify that base branch {base!r} is clean: {detail[:500]}")


def create_branch(repo, base, branch, timeout):
    proc, ok = gh_api(
        [f"repos/{repo}/git/ref/heads/{base}", "--jq", ".object.sha"],
        timeout=timeout,
        check=False,
    )
    if not ok or not proc.stdout.strip():
        detail = (proc.stderr or proc.stdout or "").strip()
        die(f"cannot read base branch {base!r}: {detail[:500]}")
    sha = proc.stdout.strip()
    proc, ok = gh_api(
        [
            "--method",
            "POST",
            f"repos/{repo}/git/refs",
            "-f",
            f"ref=refs/heads/{branch}",
            "-f",
            f"sha={sha}",
        ],
        timeout=timeout,
        check=False,
    )
    if not ok:
        detail = (proc.stderr or proc.stdout or "").strip()
        die(f"cannot create branch {branch!r}: {detail[:1000]}")
    return sha


def analyse_corpus(images):
    """Record identical files without changing the supplied dataset.

    Old builds use SHA-addressed object paths, so an intra-run duplicate can
    reuse one image blob. New builds use asset-UUID paths and publish one blob
    per asset. The difference is real work and must be reported, not removed.
    """
    by_size = {}
    for image in images:
        size = os.path.getsize(image)
        by_size.setdefault(size, []).append(image)
    groups = []
    duplicate_files = 0
    for size, candidates in sorted(by_size.items()):
        if len(candidates) < 2:
            continue
        by_hash = {}
        for image in candidates:
            by_hash.setdefault(file_sha256(image), []).append(os.path.basename(image))
        for digest, names in sorted(by_hash.items()):
            if len(names) < 2:
                continue
            duplicate_files += len(names) - 1
            groups.append(
                {
                    "sha256": digest,
                    "size_bytes": size,
                    "files": sorted(names),
                    "duplicate_files": len(names) - 1,
                }
            )
    total_bytes = sum(os.path.getsize(image) for image in images)
    return {
        "total_bytes": total_bytes,
        "duplicate_groups": groups,
        "duplicate_file_count": duplicate_files,
        "distinct_content_bytes": total_bytes
        - sum(group["size_bytes"] * group["duplicate_files"] for group in groups),
        "old_path_deduplicates_image_blobs": True,
        "new_path_publishes_one_image_blob_per_asset": True,
        "note": (
            "Identical files are kept. Old SHA-addressed paths can reuse one image blob for a "
            "duplicate; new asset-UUID paths publish a separate image blob for every asset. "
            "The old and new groups therefore perform different object work for these files."
        ),
    }


def image_files(directory, expected):
    try:
        names = sorted(
            name
            for name in os.listdir(directory)
            if name.lower().endswith((".png", ".jpg", ".jpeg", ".gif", ".webp"))
            and os.path.isfile(os.path.join(directory, name))
        )
    except OSError as error:
        die(f"cannot read image directory {directory}: {error}")
    if not names:
        die(f"no images found in {directory}")
    if expected and len(names) != expected:
        die(f"expected exactly {expected} images in {directory}, found {len(names)}")
    return [os.path.join(directory, name) for name in names]


def write_json(path, value):
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(value, handle, ensure_ascii=False, indent=2)
        handle.write("\n")


def write_config_with_r2(state, r2):
    path = os.path.join(state, "config.json")
    with open(path, encoding="utf-8") as handle:
        config = json.load(handle)
    config["cloudflare"] = {
        "enabled": True,
        "endpoint": r2["endpoint"],
        "bucket": r2["bucket"],
        "public_base_url": r2["public_base_url"],
    }
    temporary = path + ".benchmark"
    with open(temporary, "w", encoding="utf-8") as handle:
        json.dump(config, handle, ensure_ascii=False, indent=2)
        handle.write("\n")
    os.chmod(temporary, 0o600)
    os.replace(temporary, path)
    target = os.path.join(state, "cloudflare")
    os.makedirs(target, mode=0o700, exist_ok=True)
    destination = os.path.join(target, "credentials.json")
    shutil.copyfile(r2["credentials"], destination)
    os.chmod(destination, 0o600)


def configure_state(binary, state, repo, branch, r2, env, timeout):
    if os.path.exists(state):
        die(f"state directory already exists: {state}")
    os.makedirs(state, mode=0o700)
    run_checked(
        [binary, "--state-dir", state, "repo", "use", repo, "--branch", branch, "--json"],
        env,
        timeout,
        f"repo use ({repo}@{branch})",
    )
    run_checked(
        [binary, "--state-dir", state, "repo", "init", "--json"],
        env,
        timeout,
        f"repo init ({repo}@{branch})",
    )
    if r2:
        write_config_with_r2(state, r2)
    run_checked(
        [binary, "--state-dir", state, "sync", "--json"],
        env,
        timeout,
        f"sync ({repo}@{branch})",
    )


def build_runner(source, label, root, template, env, timeout, allow_dirty):
    dirty = source_dirty(source)
    if dirty and not allow_dirty:
        die(
            f"source {source} has uncommitted tracked changes; build the timing runner from a "
            "clean checkout of the revision that produced the binary, or pass --allow-dirty-source"
        )
    instrumented = os.path.join(root, "sources", label)
    try:
        instrumentation = instrument.prepare_source(source, instrumented)
    except instrument.InstrumentationError as error:
        die(f"cannot instrument source for {label}: {error}")
    build_dir = os.path.join(root, "runner-build", label)
    os.makedirs(build_dir, exist_ok=True)
    module = "github.com/Eurekaimer/TOUKO/benchupload"
    go_mod = (
        f"module {module}\n\n"
        f"go {go_directive(source)}\n\n"
        "require github.com/Eurekaimer/TOUKO v0.0.0\n\n"
        f"replace github.com/Eurekaimer/TOUKO => {json.dumps(instrumented)}\n"
    )
    with open(os.path.join(build_dir, "go.mod"), "w", encoding="utf-8") as handle:
        handle.write(go_mod)
    source_sum = os.path.join(source, "go.sum")
    if os.path.isfile(source_sum):
        shutil.copyfile(source_sum, os.path.join(build_dir, "go.sum"))
    shutil.copyfile(template, os.path.join(build_dir, "main.go"))
    output = os.path.join(root, "runners", label)
    os.makedirs(os.path.dirname(output), exist_ok=True)
    build_env = env.copy()
    build_env.update({"GOPROXY": "off", "GOTOOLCHAIN": "local", "GOFLAGS": "-mod=mod"})
    run_checked(
        ["go", "build", "-trimpath", "-buildvcs=false", "-o", output, "."],
        build_env,
        timeout,
        f"build benchmark runner for {label}",
        cwd=build_dir,
    )
    return output, dirty, instrumentation


def measure_cell(runner, state, images, namespace, group, rep, r2_state, raw_path, env, timeout, webp):
    records = []
    aborted_at = None
    started = time.monotonic()
    with open(raw_path, "w", encoding="utf-8") as raw:
        for index, image in enumerate(images):
            command = [
                runner,
                "-state",
                state,
                "-image",
                image,
                "-namespace",
                namespace,
                "-index",
                str(index),
                "-message",
                f"benchmark: {group} r2={namespace} rep={rep} image={index}",
                f"-r2-enabled={'true' if r2_state == 'on' else 'false'}",
            ]
            if webp:
                command.append("-webp")
            error = ""
            raw_record = None
            try:
                proc = subprocess.run(
                    command,
                    capture_output=True,
                    text=True,
                    timeout=timeout,
                    env=env,
                )
                output = proc.stdout.strip()
                if output:
                    raw_record = json.loads(output.splitlines()[-1])
                if proc.returncode != 0 and not error:
                    error = (proc.stderr or proc.stdout or "").strip()
            except subprocess.TimeoutExpired:
                error = f"runner timed out after {timeout}s"
            except (json.JSONDecodeError, OSError) as failure:
                error = f"runner result unreadable: {failure}"
            record = normalise_record(raw_record, index, image, r2_state, webp)
            if error and not record.get("error"):
                record["error"] = error[:1000]
            if not record["ok"] and not record["error"]:
                record["error"] = "stage or publish failed"
            raw.write(json.dumps(record, ensure_ascii=False) + "\n")
            raw.flush()
            records.append(record)
            print(
                f"  {index + 1:3d}/{len(images)} {record['file']} "
                f"add={fmt(record['add_ms'], 1)}ms commit={fmt(record['commit_ms'], 1)}ms"
                f" ingest={fmt(record['ingest_ms'], 1)}ms"
                f" git={fmt(record['git_prepare_ms'], 1)}ms"
                f" upload={fmt(record['upload_ms'], 1)}ms"
                f" r2={fmt(record['r2_ms'], 1)}ms"
                + ("" if record["ok"] else f" FAILED {record['error'][:160]}"),
                flush=True,
            )
            if not record["ok"]:
                aborted_at = index
                break
    return records, aborted_at, time.monotonic() - started


def probe_r2(runner, endpoint, bucket, public_base, credentials, probe_key, timeout):
    command = [
        runner,
        "-r2-bucket",
        bucket,
        "-r2-endpoint",
        endpoint,
        "-r2-public-base",
        public_base,
        "-r2-credentials",
        credentials,
        "-r2-probe-key",
        probe_key,
    ]
    proc = run_checked(command, command_env(), timeout, "R2 bucket/credential probe")
    try:
        result = json.loads(proc.stdout)
    except json.JSONDecodeError as error:
        die(f"R2 probe returned unreadable JSON: {error}")
    if not result.get("ok"):
        die(f"R2 probe did not confirm bucket access: {result}")
    return result


def unique_base(directory, stem):
    suffixes = (".json", ".jsonl", ".csv", ".md")
    base = os.path.join(directory, stem)
    if not any(os.path.exists(base + suffix) for suffix in suffixes):
        return base
    counter = 1
    while True:
        candidate = f"{base}-{counter}"
        if not any(os.path.exists(candidate + suffix) for suffix in suffixes):
            return candidate
        counter += 1

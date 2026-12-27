#!/usr/bin/env python3
"""Phase definitions and per-record normalisation for the upload benchmark."""

import os

# Exclusive buckets: their durations do not overlap each other. ``other`` is
# the residual CLI work (flag parsing, state/config load, input open, JSON
# output) and closes the sum to total. Nested phases may overlap their parent.
PHASES = [
    "ingest",
    "metadata",
    "install_rest",
    "verify",
    "save",
    "git_prepare",
    "upload",
    "commit_git",
    "r2",
    "plan",
    "journal",
    "finalize",
    "cleanup",
    "other",
    "decode",
    "webp",
    "hash",
    "verify_hash",
    "upload_hash",
    "total_hash",
    "r2_put",
    "r2_ingest",
    "r2_hash",
]
EXCLUSIVE_PHASES = [
    "ingest",
    "metadata",
    "install_rest",
    "verify",
    "save",
    "git_prepare",
    "upload",
    "commit_git",
    "r2",
    "plan",
    "journal",
    "finalize",
    "cleanup",
]
NESTED_PHASES = {
    "decode": "ingest",
    "webp": "ingest",
    "hash": "ingest",
    "verify_hash": "verify",
    "upload_hash": "upload",
    "total_hash": "multiple hash parents",
    "r2_put": "r2",
    "r2_ingest": "r2",
    "r2_hash": "r2",
}

# What each recorded span actually covers. This is written into the JSON so a
# reader never has to infer a phase from its name.
PHASE_DEFINITIONS = {
    "ingest": "whole image.ingest call in add: read source once into a temporary, fsync, header decode, optional WebP",
    "decode": "nested in ingest: stdimage DecodeConfig header parse; with --webp also the full pixel decode inside conversion",
    "webp": "nested in ingest: full pixel decode, WebP encode and fsync; absent unless --webp converts this PNG/JPEG",
    "hash": "nested in ingest: SHA-256 digest writes during the initial source copy",
    "verify_hash": "nested in verify: SHA-256 digest writes during add staging read-back and commit reused-object verification",
    "upload_hash": "nested in upload: SHA-256 digest writes while re-reading staged image bytes for the Git blob upload",
    "total_hash": "sum of add ingest.hash + add verify.hash + commit verify.hash + commit upload.hash + commit ingest.hash; nested and non-additive; SHA-256 writes over image bytes only (no sha256.New/Sum, metadata hashes or SDK signing)",
    "metadata": "PrepareInput plus applyPrepared: asset identity, title/tags/collections, path and local staged plan",
    "install_rest": "installPrepared minus verify and save: staging directory setup and payload rename",
    "verify": "staging verifyFile (size, header, full SHA-256 read-back, fsync) plus reused-object verification in commit",
    "save": "local index save after staging the add",
    "git_prepare": "authoritative ReadSnapshot plus PlanCommit in commit",
    "upload": "image blob uploads plus metadata blob uploads to the Git backend",
    "commit_git": "CreateTree plus CreateCommit plus UpdateRef",
    "plan": "plannedSnapshot construction from the accepted writes",
    "journal": "durable publication journal save",
    "finalize": "local index save after publication",
    "cleanup": "local unreferenced payload cleanup after publication",
    "r2": "whole Cloudflare publication hook: HEAD checks, PUT, read-back verification and ledger save; with R2 off no call is made, the phase is null and the hook's residual overhead lands in other",
    "r2_put": "nested in r2: one PutObject including its read-back HEAD",
    "r2_ingest": "nested in r2: re-reading the committed blob into a temporary before PUT",
    "r2_hash": "nested in r2: SHA-256 writes during that re-read",
    "other": "residual CLI work not covered by an exclusive bucket (flag parsing, config/state load, locking, JSON output)",
}

FIELDS = [
    "index",
    "file",
    "size_bytes",
    "add_ns",
    "add_ms",
    "commit_ns",
    "commit_ms",
    "total_ns",
    "total_ms",
]
for _phase in PHASES:
    FIELDS.extend([_phase + "_ns", _phase + "_ms"])
FIELDS.extend(
    [
        "phases_available",
        "r2_applicable",
        "unavailable_phases",
        "add_ok",
        "commit_ok",
        "ok",
        "error",
        "r2_enabled",
        "r2_status",
        "r2_failed",
        "r2_pending",
        "r2_error_code",
        "r2_object_paths",
    ]
)

# Private mode requires a dedicated bucket. Public mode is only reachable with
# --published-mapping after every input byte has been fetched and hashed from an
# already-public URL; the default workspace bucket/endpoint are used there.
R2_DEFAULT_PUBLIC_BASE = "https://private.invalid"
# A `.invalid` URL is benchmark metadata only. It does not hide objects in a
# public bucket, so it is never accepted as proof of privacy.
PUBLISHED_FETCH_ATTEMPTS = 3
PUBLISHED_PREFIX_PREFIX = "b"
PUBLISHED_PREFIX_BYTES = 16  # 128-bit unpredictable nonce

LABELS = ("old", "new")
R2_STATES = ("off", "on")


def _ns(value):
    return None if value is None else int(value)


def _sum_present(values):
    present = [value for value in values if value is not None]
    return sum(present) if present else None


def derive_phases(raw):
    """Map raw span names to the report's phase buckets.

    A missing span means the phase did not run or was not measured; it stays
    None instead of becoming a fabricated zero.
    """
    add = raw.get("phases_add")
    commit = raw.get("phases_commit")
    if not isinstance(add, dict) or not isinstance(commit, dict) or not (add or commit):
        return None
    ingest = _ns(add.get("add.ingest"))
    verify_add = _ns(add.get("add.verify"))
    save = _ns(add.get("add.save"))
    install = _ns(add.get("add.install"))
    install_rest = None
    if install is not None:
        install_rest = max(0, install - (verify_add or 0) - (save or 0))
    hashes = {
        "add_ingest": _ns(add.get("ingest.hash")),
        "add_verify": _ns(add.get("verify.hash")),
        "commit_verify": _ns(commit.get("verify.hash")),
        "commit_upload": _ns(commit.get("upload.hash")),
        "commit_ingest": _ns(commit.get("ingest.hash")),
    }
    phases = {
        "ingest": ingest,
        "metadata": _ns(add.get("add.metadata")),
        "install_rest": install_rest,
        "verify": _sum_present([verify_add, _ns(commit.get("commit.verify"))]),
        "save": save,
        "git_prepare": _ns(commit.get("commit.prepare")),
        "upload": _sum_present(
            [_ns(commit.get("commit.upload")), _ns(commit.get("commit.metadata_blob"))]
        ),
        "commit_git": _sum_present(
            [
                _ns(commit.get("commit.tree")),
                _ns(commit.get("commit.commit")),
                _ns(commit.get("commit.ref")),
            ]
        ),
        "r2": _ns(commit.get("commit.r2")),
        "plan": _ns(commit.get("commit.plan")),
        "journal": _ns(commit.get("commit.journal")),
        "finalize": _ns(commit.get("commit.finalize")),
        "cleanup": _ns(commit.get("commit.cleanup")),
        "decode": _ns(add.get("ingest.decode")),
        "webp": _ns(add.get("ingest.webp")),
        "hash": hashes["add_ingest"],
        "verify_hash": _sum_present([hashes["add_verify"], hashes["commit_verify"]]),
        "upload_hash": hashes["commit_upload"],
        "total_hash": _sum_present(list(hashes.values())),
        "r2_put": _ns(commit.get("commit.r2_put")),
        "r2_ingest": _ns(commit.get("ingest.stream")) if commit.get("commit.r2") is not None else None,
        "r2_hash": hashes["commit_ingest"] if commit.get("commit.r2") is not None else None,
    }
    total = _sum_present([_ns(raw.get("add_ns")), _ns(raw.get("commit_ns"))])
    exclusive = [phases[name] for name in EXCLUSIVE_PHASES if phases[name] is not None]
    phases["other"] = None
    if total is not None:
        phases["other"] = max(0, total - sum(exclusive))
    return phases


def normalise_record(raw, index, image, r2_state, webp_convert):
    record = {
        "index": index,
        "file": os.path.basename(image),
        "size_bytes": os.path.getsize(image),
        "add_ns": None,
        "commit_ns": None,
        "total_ns": None,
        "add_ok": False,
        "commit_ok": False,
        "ok": False,
        "error": "",
        "phases_available": False,
        "r2_applicable": r2_state == "on",
        "r2_enabled": False,
        "r2_status": "",
        "r2_failed": 0,
        "r2_pending": 0,
        "r2_error_code": "",
    }
    if isinstance(raw, dict):
        for name in (
            "add_ns",
            "commit_ns",
            "total_ns",
            "add_ok",
            "commit_ok",
            "ok",
            "error",
            "r2_items",
            "r2_enabled",
            "r2_status",
            "r2_failed",
            "r2_pending",
            "r2_error_code",
        ):
            if name in raw:
                record[name] = raw[name]
    for name in ("add_ns", "commit_ns", "total_ns"):
        value = _ns(record[name])
        record[name] = value
        record[name.replace("_ns", "_ms")] = None if value is None else round(value / 1e6, 3)
    phases = derive_phases(raw) if isinstance(raw, dict) else None
    record["phases_available"] = phases is not None
    unavailable = {}
    if phases is None:
        phases = {name: None for name in PHASES}
        unavailable = {
            name: "phase instrumentation was not present in the runner output"
            for name in PHASES
        }
    else:
        if r2_state != "on":
            # The publication hook still returns immediately, but no R2 call
            # was made; report the phase as not applicable, never as zero.
            for name in ("r2", "r2_put", "r2_ingest", "r2_hash"):
                phases[name] = None
                unavailable[name] = "R2 disabled for this cell"
            exclusive = [phases[name] for name in EXCLUSIVE_PHASES if phases[name] is not None]
            total = record["total_ns"]
            phases["other"] = None if total is None else max(0, total - sum(exclusive))
        if phases.get("webp") is None:
            extension = os.path.splitext(image)[1].lower()
            if not webp_convert:
                unavailable["webp"] = "WebP conversion disabled for this run"
            elif extension in (".gif", ".webp"):
                unavailable["webp"] = "input format is never converted"
            else:
                unavailable["webp"] = "conversion span was not recorded"
        for name in PHASES:
            if phases.get(name) is None and name not in unavailable:
                unavailable[name] = "span was not recorded for this image"
    for name in PHASES:
        value = phases.get(name)
        record[name + "_ns"] = value
        record[name + "_ms"] = None if value is None else round(value / 1e6, 3)
    record["phase_unavailable"] = unavailable
    record["unavailable_phases"] = "; ".join(
        f"{name}={reason}" for name, reason in unavailable.items()
    )
    failed = record.get("r2_failed")
    pending = record.get("r2_pending")
    invalid_counts = (
        isinstance(failed, bool)
        or not isinstance(failed, int)
        or isinstance(pending, bool)
        or not isinstance(pending, int)
    )
    if r2_state == "on":
        if invalid_counts:
            failed, pending = 0, 0
        record["r2_failed"] = failed
        record["r2_pending"] = pending
        if record.get("ok"):
            if record.get("r2_enabled") is not True:
                record["ok"] = False
                record["error"] = "R2-on record was not marked r2_enabled by the runner"
            elif record.get("r2_status") != "synced":
                record["ok"] = False
                record["error"] = (
                    f"R2 publication not synced (status={record.get('r2_status')!r}, "
                    f"failed={failed}, pending={pending}, "
                    f"error_code={record.get('r2_error_code')!r})"
                )
            elif failed != 0 or pending != 0 or invalid_counts:
                record["ok"] = False
                record["error"] = (
                    f"R2 publication incomplete (status={record.get('r2_status')!r}, "
                    f"failed={record.get('r2_failed')}, pending={record.get('r2_pending')})"
                )
    else:
        record["r2_enabled"] = False
        record["r2_failed"] = 0
        record["r2_pending"] = 0
        record["r2_status"] = ""
        record["r2_error_code"] = ""
        record["r2_items"] = []
    record["ok"] = bool(record.get("ok"))
    record["r2_object_paths"] = ";".join(
        item.get("object_path", "")
        for item in record.get("r2_items") or []
        if item.get("object_path")
    )
    return record

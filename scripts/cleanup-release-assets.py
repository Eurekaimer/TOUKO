#!/usr/bin/env python3
"""Safely clean up uploaded GitHub Release assets for older TOUKO releases.

Retention policy (per independent channel: stable, alpha, beta):
  - Keep ALL uploaded assets on the highest SemVer published release in each channel.
  - Delete ONLY uploaded Release assets on older mutable releases in that channel.
  - NEVER delete Git tags, commits, Release objects, Release notes, or GitHub
    auto-generated source archives.

Safety guarantees:
  - Skips draft releases, unrecognized tags, and immutable releases.
  - Halts cleanup for a channel if its latest release has missing, empty,
    un-uploaded, or incomplete assets/checksums.
  - Supports --dry-run (prints planned deletions without executing any DELETE).
  - Paginates GitHub REST API responses completely for both releases and assets.
  - Idempotent: re-running after cleanup is a no-op; HTTP 404 on asset deletion
    is treated as already deleted.
"""

from __future__ import annotations

import argparse
from dataclasses import dataclass, field
from functools import total_ordering
import json
import os
import re
import subprocess
import sys
from typing import Any, Protocol
import urllib.error
import urllib.parse
import urllib.request

CHANNELS = ("stable", "alpha", "beta")
DEFAULT_REQUIRED_TARGETS = (
    "linux_amd64",
    "linux_arm64",
    "windows_amd64",
    "darwin_amd64",
    "darwin_arm64",
)

# Strict SemVer tag format for TOUKO release channels:
#   Stable: vMAJOR.MINOR.PATCH
#   Alpha:  vMAJOR.MINOR.PATCH-alpha or vMAJOR.MINOR.PATCH-alpha.<identifiers>
#   Beta:   vMAJOR.MINOR.PATCH-beta  or vMAJOR.MINOR.PATCH-beta.<identifiers>
_TAG_RE = re.compile(
    r"^v(?P<major>0|[1-9]\d*)\.(?P<minor>0|[1-9]\d*)\.(?P<patch>0|[1-9]\d*)"
    r"(?:-(?P<channel>alpha|beta)(?:\.(?P<prerelease>[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?)?$"
)
_NUMERIC_IDENT_RE = re.compile(r"^(?:0|[1-9]\d*)$")
_ALL_DIGITS_RE = re.compile(r"^\d+$")
_ASSET_DELETE_PATH_RE = re.compile(
    r"^/repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/releases/assets/[0-9]+$"
)
_REPO_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")


@total_ordering
@dataclass(frozen=True)
class ParsedTag:
    raw: str
    major: int
    minor: int
    patch: int
    channel: str
    prerelease: tuple[int | str, ...] = ()

    @property
    def version_no_v(self) -> str:
        return self.raw[1:]

    def _cmp_key(self) -> tuple[Any, ...]:
        # Within a channel, SemVer 2.0.0 compares (major, minor, patch), then
        # dot-separated prerelease identifiers: numeric < alphanumeric, numeric
        # compared as integers, shorter prefix < longer.
        return (self.major, self.minor, self.patch, self.prerelease)

    def __eq__(self, other: object) -> bool:
        if not isinstance(other, ParsedTag):
            return NotImplemented
        return self.channel == other.channel and self._cmp_key() == other._cmp_key()

    def __lt__(self, other: object) -> bool:
        if not isinstance(other, ParsedTag):
            return NotImplemented
        if (self.major, self.minor, self.patch) != (other.major, other.minor, other.patch):
            return (self.major, self.minor, self.patch) < (
                other.major,
                other.minor,
                other.patch,
            )
        # Same core version: compare prerelease identifiers per SemVer 2.0.0.
        if not self.prerelease and not other.prerelease:
            return False
        if not self.prerelease:
            # Stable (no prerelease) > prerelease; within the same channel both
            # either have channel=="stable" or both are prereleases, where empty
            # suffix (e.g. v1.0.0-alpha) < non-empty suffix (v1.0.0-alpha.1).
            return self.channel != "stable"
        if not other.prerelease:
            return other.channel == "stable"
        for left, right in zip(self.prerelease, other.prerelease):
            if left == right:
                continue
            if isinstance(left, int) and isinstance(right, int):
                return left < right
            if isinstance(left, int) != isinstance(right, int):
                # SemVer 2.0.0 §11.4.3: numeric identifiers always have lower
                # precedence than non-numeric identifiers.
                return isinstance(left, int)
            return str(left) < str(right)
        return len(self.prerelease) < len(other.prerelease)


def parse_release_tag(tag: str) -> ParsedTag | None:
    """Parse a release tag into a SemVer channel tuple, or None if unrecognized."""
    if not isinstance(tag, str):
        return None
    match = _TAG_RE.fullmatch(tag.strip())
    if not match:
        return None
    channel = match.group("channel") or "stable"
    prerelease_raw = match.group("prerelease")
    prerelease_parts: list[int | str] = []
    if prerelease_raw:
        for part in prerelease_raw.split("."):
            if _ALL_DIGITS_RE.fullmatch(part):
                if not _NUMERIC_IDENT_RE.fullmatch(part):
                    # SemVer 2.0.0 forbids leading zeros in numeric identifiers.
                    return None
                prerelease_parts.append(int(part))
            else:
                prerelease_parts.append(part)
    return ParsedTag(
        raw=tag.strip(),
        major=int(match.group("major")),
        minor=int(match.group("minor")),
        patch=int(match.group("patch")),
        channel=channel,
        prerelease=tuple(prerelease_parts),
    )


class APIError(RuntimeError):
    def __init__(self, status: int, message: str):
        super().__init__(f"GitHub API HTTP {status}: {message}")
        self.status = status
        self.message = message


class GitHubClient(Protocol):
    def get_json(self, path: str) -> Any: ...
    def delete(self, path: str) -> int: ...


class GhCLIClient:
    """GitHub REST client backed by `gh api` (no external Python packages)."""

    def get_json(self, path: str) -> Any:
        proc = subprocess.run(
            ["gh", "api", "-H", "Accept: application/vnd.github+json", path],
            capture_output=True,
            text=True,
        )
        if proc.returncode != 0:
            status = _extract_http_status(proc.stderr)
            raise APIError(status, proc.stderr.strip() or f"gh api failed for {path}")
        return json.loads(proc.stdout)

    def delete(self, path: str) -> int:
        _assert_safe_asset_delete_path(path)
        proc = subprocess.run(
            [
                "gh",
                "api",
                "--method",
                "DELETE",
                "-H",
                "Accept: application/vnd.github+json",
                path,
            ],
            capture_output=True,
            text=True,
        )
        if proc.returncode != 0:
            status = _extract_http_status(proc.stderr)
            raise APIError(status, proc.stderr.strip() or f"gh api DELETE failed for {path}")
        return 204


class UrllibGitHubClient:
    """Fallback GitHub REST client using Python stdlib urllib + token."""

    def __init__(self, token: str, api_base: str = "https://api.github.com"):
        self.token = token
        self.api_base = api_base.rstrip("/")

    def _headers(self) -> dict[str, str]:
        headers = {
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": "touko-release-cleanup",
        }
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        return headers

    def get_json(self, path: str) -> Any:
        req = urllib.request.Request(
            self.api_base + path, headers=self._headers(), method="GET"
        )
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                return json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as exc:
            body = exc.read().decode("utf-8", errors="replace")
            raise APIError(exc.code, body) from exc

    def delete(self, path: str) -> int:
        _assert_safe_asset_delete_path(path)
        req = urllib.request.Request(
            self.api_base + path, headers=self._headers(), method="DELETE"
        )
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                return resp.status
        except urllib.error.HTTPError as exc:
            body = exc.read().decode("utf-8", errors="replace")
            raise APIError(exc.code, body) from exc


def _extract_http_status(text: str) -> int:
    match = re.search(r"HTTP\s+(\d{3})", text)
    return int(match.group(1)) if match else 500


def _assert_safe_asset_delete_path(path: str) -> None:
    """Hard guardrail: only release asset deletion endpoints are ever permitted."""
    if not _ASSET_DELETE_PATH_RE.fullmatch(path):
        raise ValueError(f"Refusing unsafe DELETE path: {path!r}")


def paginate_list(client: GitHubClient, base_path: str, per_page: int = 100, max_pages: int = 100) -> list[dict[str, Any]]:
    items: list[dict[str, Any]] = []
    sep = "&" if "?" in base_path else "?"
    for page in range(1, max_pages + 1):
        batch = client.get_json(f"{base_path}{sep}per_page={per_page}&page={page}")
        if not isinstance(batch, list):
            raise RuntimeError(f"Expected JSON list from {base_path}, got {type(batch).__name__}")
        items.extend(batch)
        if len(batch) < per_page:
            break
    else:
        raise RuntimeError(f"Pagination exceeded safety limit ({max_pages} pages) for {base_path}")
    return items


def list_all_releases(client: GitHubClient, repo: str) -> list[dict[str, Any]]:
    return paginate_list(client, f"/repos/{repo}/releases")


def list_release_assets(client: GitHubClient, repo: str, release: dict[str, Any]) -> list[dict[str, Any]]:
    release_id = release.get("id")
    if release_id is None:
        return list(release.get("assets") or [])
    return paginate_list(client, f"/repos/{repo}/releases/{release_id}/assets")


def validate_latest_assets(
    parsed: ParsedTag,
    assets: list[dict[str, Any]],
    required_targets: tuple[str, ...],
) -> list[str]:
    """Return a list of integrity problems; empty list means the latest release is complete."""
    problems: list[str] = []
    if not assets:
        return ["release has no uploaded assets"]

    names: set[str] = set()
    for asset in assets:
        name = str(asset.get("name") or "")
        if not name:
            problems.append("an asset is missing its name")
            continue
        names.add(name)
        state = asset.get("state")
        if state is not None and state != "uploaded":
            problems.append(f"asset {name} is in state {state!r}, not 'uploaded'")
        size = asset.get("size")
        if not isinstance(size, int) or size <= 0:
            problems.append(f"asset {name} has non-positive size {size!r}")

    archives: set[str] = set()
    checksums: set[str] = set()
    for name in names:
        if name.endswith(".tar.gz"):
            archives.add(name.removesuffix(".tar.gz"))
        elif name.endswith(".zip"):
            archives.add(name.removesuffix(".zip"))
        elif name.endswith(".sha256"):
            checksums.add(name.removesuffix(".sha256"))

    if not archives:
        problems.append("no archive (.tar.gz/.zip) assets found")
    for stem in sorted(archives - checksums):
        problems.append(f"archive {stem} is missing its .sha256 checksum")
    for stem in sorted(checksums - archives):
        problems.append(f"checksum {stem}.sha256 has no matching archive")

    version = parsed.version_no_v
    for target in required_targets:
        ext = ".zip" if target.startswith("windows_") else ".tar.gz"
        expected_archive = f"touko_{version}_{target}{ext}"
        expected_sha = f"touko_{version}_{target}.sha256"
        if expected_archive not in names:
            problems.append(f"missing expected archive {expected_archive}")
        if expected_sha not in names:
            problems.append(f"missing expected checksum {expected_sha}")

    return problems


@dataclass
class AssetAction:
    channel: str
    tag: str
    release_id: int
    asset_id: int
    asset_name: str
    size: int
    status: str  # planned | deleted | already_deleted | skipped_immutable


@dataclass
class ChannelReport:
    channel: str
    kept_tag: str | None = None
    halted_reason: str | None = None
    actions: list[AssetAction] = field(default_factory=list)
    skipped_releases: list[tuple[str, str]] = field(default_factory=list)


@dataclass
class CleanupReport:
    repo: str
    dry_run: bool
    channels: dict[str, ChannelReport] = field(default_factory=dict)
    skipped_global: list[tuple[str, str]] = field(default_factory=list)
    aborted_reason: str | None = None


def run_cleanup(
    client: GitHubClient,
    repo: str,
    *,
    channels: tuple[str, ...] = CHANNELS,
    dry_run: bool = True,
    expected_tag: str | None = None,
    required_targets: tuple[str, ...] = DEFAULT_REQUIRED_TARGETS,
) -> CleanupReport:
    if not _REPO_RE.fullmatch(repo):
        raise ValueError(f"Invalid repository slug: {repo!r}")

    report = CleanupReport(repo=repo, dry_run=dry_run)

    target_channels = list(channels)
    expected_parsed: ParsedTag | None = None
    if expected_tag:
        expected_parsed = parse_release_tag(expected_tag)
        if expected_parsed is None:
            report.aborted_reason = (
                f"expected tag {expected_tag!r} is not a recognized SemVer release tag; "
                "aborting cleanup"
            )
            return report
        # Automatically scope to the newly published release's channel so
        # publishing one channel can never affect any other channel.
        target_channels = [expected_parsed.channel]

    releases = list_all_releases(client, repo)
    by_channel: dict[str, list[tuple[ParsedTag, dict[str, Any]]]] = {
        ch: [] for ch in CHANNELS
    }

    for rel in releases:
        tag = str(rel.get("tag_name") or "")
        if rel.get("draft"):
            report.skipped_global.append((tag or f"id:{rel.get('id')}", "draft"))
            continue
        parsed = parse_release_tag(tag)
        if parsed is None:
            report.skipped_global.append((tag or f"id:{rel.get('id')}", "unrecognized_tag"))
            continue
        by_channel[parsed.channel].append((parsed, rel))

    for ch in target_channels:
        ch_report = ChannelReport(channel=ch)
        report.channels[ch] = ch_report

        entries = by_channel.get(ch, [])
        if not entries:
            continue

        # Sort highest SemVer first (never lexicographical string sort).
        entries.sort(key=lambda item: item[0], reverse=True)

        if expected_parsed is not None and expected_parsed.channel == ch:
            matched = [item for item in entries if item[0].raw == expected_parsed.raw]
            if not matched:
                ch_report.halted_reason = (
                    f"expected published release {expected_parsed.raw} was not found "
                    "among non-draft releases"
                )
                continue
            exp_parsed, exp_rel = matched[0]
            exp_assets = list_release_assets(client, repo, exp_rel)
            exp_problems = validate_latest_assets(exp_parsed, exp_assets, required_targets)
            if exp_problems:
                ch_report.halted_reason = (
                    f"newly published release {exp_parsed.raw} failed asset completeness "
                    f"check: {'; '.join(exp_problems)}"
                )
                continue

        latest_parsed, latest_rel = entries[0]
        ch_report.kept_tag = latest_parsed.raw
        latest_assets = list_release_assets(client, repo, latest_rel)
        problems = validate_latest_assets(latest_parsed, latest_assets, required_targets)
        if problems:
            ch_report.halted_reason = (
                f"latest release {latest_parsed.raw} failed asset completeness check: "
                f"{'; '.join(problems)}"
            )
            continue

        for old_parsed, old_rel in entries[1:]:
            if old_rel.get("immutable"):
                ch_report.skipped_releases.append((old_parsed.raw, "immutable"))
                continue
            assets = list_release_assets(client, repo, old_rel)
            if not assets:
                continue
            release_id = int(old_rel["id"])
            for asset in assets:
                asset_id = int(asset["id"])
                asset_name = str(asset.get("name") or "")
                size = int(asset.get("size") or 0)
                if dry_run:
                    ch_report.actions.append(
                        AssetAction(
                            channel=ch,
                            tag=old_parsed.raw,
                            release_id=release_id,
                            asset_id=asset_id,
                            asset_name=asset_name,
                            size=size,
                            status="planned",
                        )
                    )
                    continue

                delete_path = f"/repos/{repo}/releases/assets/{asset_id}"
                try:
                    client.delete(delete_path)
                    status = "deleted"
                except APIError as exc:
                    if exc.status == 404:
                        status = "already_deleted"
                    elif exc.status in (403, 422) and "immutable" in exc.message.lower():
                        ch_report.skipped_releases.append((old_parsed.raw, "immutable"))
                        status = "skipped_immutable"
                        ch_report.actions.append(
                            AssetAction(
                                channel=ch,
                                tag=old_parsed.raw,
                                release_id=release_id,
                                asset_id=asset_id,
                                asset_name=asset_name,
                                size=size,
                                status=status,
                            )
                        )
                        break
                    else:
                        raise
                ch_report.actions.append(
                    AssetAction(
                        channel=ch,
                        tag=old_parsed.raw,
                        release_id=release_id,
                        asset_id=asset_id,
                        asset_name=asset_name,
                        size=size,
                        status=status,
                    )
                )

    return report


def format_report(report: CleanupReport) -> str:
    mode = "DRY-RUN" if report.dry_run else "LIVE"
    lines = [f"TOUKO Release Asset Cleanup [{mode}] ({report.repo})"]
    if report.aborted_reason:
        lines.append(f"ABORTED: {report.aborted_reason}")
        return "\n".join(lines)

    if report.skipped_global:
        lines.append("Skipped releases:")
        for tag, reason in report.skipped_global:
            lines.append(f"  - {tag}: {reason}")

    total_actions = 0
    for ch, ch_report in report.channels.items():
        lines.append(f"\nChannel [{ch}]:")
        if ch_report.halted_reason:
            lines.append(f"  HALTED: {ch_report.halted_reason}")
            continue
        if not ch_report.kept_tag:
            lines.append("  No published releases found.")
            continue
        lines.append(f"  Keep latest: {ch_report.kept_tag}")
        for tag, reason in ch_report.skipped_releases:
            lines.append(f"  Skip release {tag}: {reason}")
        if not ch_report.actions:
            lines.append("  No old release assets to clean.")
            continue
        for action in ch_report.actions:
            total_actions += 1
            lines.append(
                f"  [{action.status}] {action.tag} -> asset #{action.asset_id} "
                f"{action.asset_name} ({action.size} bytes)"
            )

    lines.append(f"\nSummary: {total_actions} asset(s) {'planned for deletion' if report.dry_run else 'processed'}.")
    return "\n".join(lines)


def _select_client(transport: str) -> GitHubClient:
    if transport == "gh":
        return GhCLIClient()
    if transport == "urllib":
        token = os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN") or ""
        return UrllibGitHubClient(token=token)
    raise ValueError(f"Unsupported transport: {transport}")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description=(
            "Delete uploaded assets from older TOUKO GitHub Releases while "
            "keeping the latest release's assets per channel (stable/alpha/beta)."
        )
    )
    parser.add_argument(
        "--repo",
        default=os.environ.get("GH_REPO") or os.environ.get("GITHUB_REPOSITORY") or "",
        help="GitHub repository in OWNER/REPO format (defaults to GH_REPO / GITHUB_REPOSITORY).",
    )
    parser.add_argument(
        "--channel",
        choices=("all", *CHANNELS),
        default="all",
        help="Target channel to clean (default: all). Overridden by --expected-tag's channel.",
    )
    parser.add_argument(
        "--expected-tag",
        default="",
        help="Newly published tag that triggered cleanup; validates it and scopes cleanup to its channel.",
    )
    parser.add_argument(
        "--require-targets",
        default=",".join(DEFAULT_REQUIRED_TARGETS),
        help="Comma-separated platform targets required on the latest release (empty to disable target check).",
    )
    mode_group = parser.add_mutually_exclusive_group()
    mode_group.add_argument(
        "--dry-run",
        dest="dry_run",
        action="store_true",
        default=True,
        help="Preview planned asset deletions without deleting anything (default).",
    )
    mode_group.add_argument(
        "--execute",
        dest="dry_run",
        action="store_false",
        help="Actually delete eligible old release assets.",
    )
    parser.add_argument(
        "--transport",
        choices=("gh", "urllib"),
        default="gh",
        help="GitHub API client transport (default: gh).",
    )
    parser.add_argument(
        "--json",
        dest="emit_json",
        action="store_true",
        help="Print machine-readable JSON summary instead of human-readable text.",
    )
    args = parser.parse_args(argv)

    if not args.repo:
        parser.error("--repo OWNER/REPO (or GH_REPO / GITHUB_REPOSITORY) is required")

    channels = CHANNELS if args.channel == "all" else (args.channel,)
    required_targets = tuple(
        t.strip() for t in args.require_targets.split(",") if t.strip()
    )
    client = _select_client(args.transport)
    report = run_cleanup(
        client,
        args.repo,
        channels=channels,
        dry_run=args.dry_run,
        expected_tag=args.expected_tag or None,
        required_targets=required_targets,
    )

    if args.emit_json:
        payload = {
            "repo": report.repo,
            "dry_run": report.dry_run,
            "aborted_reason": report.aborted_reason,
            "skipped_global": [
                {"tag": t, "reason": r} for t, r in report.skipped_global
            ],
            "channels": {
                ch: {
                    "kept_tag": cr.kept_tag,
                    "halted_reason": cr.halted_reason,
                    "skipped_releases": [
                        {"tag": t, "reason": r} for t, r in cr.skipped_releases
                    ],
                    "actions": [a.__dict__ for a in cr.actions],
                }
                for ch, cr in report.channels.items()
            },
        }
        print(json.dumps(payload, indent=2, ensure_ascii=False))
    else:
        print(format_report(report))

    if report.aborted_reason:
        return 1
    if args.expected_tag and any(cr.halted_reason for cr in report.channels.values()):
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

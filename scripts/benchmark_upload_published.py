#!/usr/bin/env python3
"""Published-corpus URL validation and mapping helpers for the upload benchmark."""

import json
import os
import re
import urllib.request
from urllib.parse import urlparse

from benchmark_upload_support import die

class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """Refuse redirects so a public proof never follows away from its origin."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        die(
            f"published content URL {req.full_url} redirected (HTTP {code}) to {newurl}; "
            "redirects are refused"
        )


def public_base_origin(base_url):
    """Parse and validate the configured HTTPS public base."""
    if not isinstance(base_url, str) or not base_url.strip():
        die("the default workspace Cloudflare public_base_url is missing")
    try:
        parsed = urlparse(base_url)
        port = parsed.port
    except ValueError as error:
        die(f"invalid Cloudflare public_base_url {base_url!r}: {error}")
    if parsed.scheme != "https":
        die(f"Cloudflare public_base_url must be HTTPS, got {base_url!r}")
    if not parsed.hostname:
        die(f"Cloudflare public_base_url has no host: {base_url!r}")
    if parsed.username or parsed.password:
        die("Cloudflare public_base_url must not contain credentials")
    if parsed.query or parsed.fragment or parsed.params:
        die("Cloudflare public_base_url must not contain a query, fragment or parameters")
    if parsed.path and not parsed.path.startswith("/"):
        die(f"Cloudflare public_base_url has an invalid path: {base_url!r}")
    if "//" in parsed.path:
        die("Cloudflare public_base_url must not contain an empty path segment")
    if port is not None and not (1 <= port <= 65535):
        die("Cloudflare public_base_url has an invalid port")
    return parsed


def url_under_public_base(url, base):
    """Return True only for an exact HTTPS origin/base-path match.

    The comparison is deliberately strict: same scheme, host, effective port
    and an object path below the configured base path. Userinfo, queries,
    fragments, empty segments and dot segments are refused so a mapping cannot
    point the proof at a different origin or a path-traversal URL.
    """
    if not isinstance(url, str) or not url:
        return False
    try:
        parsed = urlparse(url)
        port = parsed.port
    except ValueError:
        return False
    if parsed.scheme != "https" or not parsed.hostname:
        return False
    if parsed.username or parsed.password:
        return False
    if parsed.query or parsed.fragment or parsed.params:
        return False
    if parsed.hostname.rstrip(".").lower() != base.hostname.rstrip(".").lower():
        return False
    if (port or 443) != (base.port or 443):
        return False
    base_path = base.path.rstrip("/")
    prefix = base_path + "/" if base_path else "/"
    if not parsed.path.startswith(prefix):
        return False
    remainder = parsed.path[len(prefix) :]
    if not remainder or remainder.endswith("/"):
        return False
    segments = remainder.split("/")
    if any(segment in ("", ".", "..") for segment in segments):
        return False
    return True


def load_published_mapping(path):
    """Load only fully migrated rows with a SHA-256, size and new R2 URL."""
    try:
        with open(path, encoding="utf-8") as handle:
            data = json.load(handle)
    except (OSError, ValueError) as error:
        die(f"cannot read published mapping {path}: {error}")
    if isinstance(data, dict):
        data = data.get("items")
    if not isinstance(data, list):
        die(f"published mapping {path} must be a JSON array of objects")
    entries = []
    for index, item in enumerate(data):
        if not isinstance(item, dict):
            die(f"published mapping entry {index} is not an object")
        status = (item.get("status") or "").strip()
        if status != "migrated":
            continue
        sha256 = item.get("sha256")
        size = item.get("size_bytes")
        url = item.get("new_r2_url")
        new_path = item.get("new_path")
        if not isinstance(sha256, str) or not re.fullmatch(r"[0-9a-f]{64}", sha256):
            die(f"published mapping entry {index} has no lowercase SHA-256")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            die(f"published mapping entry {index} has no positive size_bytes")
        if not isinstance(url, str) or not url:
            die(f"published mapping entry {index} has no new_r2_url")
        if not isinstance(new_path, str) or not new_path:
            die(f"published mapping entry {index} has no new_path")
        if (
            new_path.startswith("/")
            or "\\" in new_path
            or any(part in ("", ".", "..") for part in new_path.split("/"))
        ):
            die(f"published mapping entry {index} has an unsafe new_path: {new_path!r}")
        entries.append(
            {
                "asset_id": item.get("asset_id"),
                "sha256": sha256,
                "size_bytes": size,
                "new_r2_url": url,
                "new_path": new_path,
            }
        )
    if not entries:
        die(f"published mapping {path} has no migrated entries")
    return entries


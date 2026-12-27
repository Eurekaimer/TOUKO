#!/usr/bin/env python3
"""Deterministic PNG fixture generation for the local benchmark."""

from __future__ import annotations

import hashlib
import struct
import zlib

from benchmark_core import PNG_SIGNATURE, require, sha256_bytes

def png_chunk(kind, payload):
    crc = zlib.crc32(kind + payload) & 0xFFFFFFFF
    return struct.pack(">I", len(payload)) + kind + payload + struct.pack(">I", crc)


def make_png(seed, index, width, height):
    """Build a deterministic 8-bit RGB PNG whose bytes depend on seed and index."""
    marker = hashlib.sha256(
        f"touko-benchmark-marker:{seed}:{index}".encode("ascii")
    ).digest()
    raw = bytearray()
    for y in range(height):
        digest = hashlib.sha256(
            f"touko-benchmark-v1:{seed}:{index}:{y}".encode("ascii")
        ).digest()
        row = bytearray((digest[0], digest[1], digest[2]) * width)
        if y == 0:
            # An index-specific marker guarantees distinct bytes even if the
            # row-color derivation is ever refactored.
            for offset in range(min(len(marker), len(row))):
                row[offset] = marker[offset]
        raw.append(0)  # PNG filter type: none
        raw.extend(row)
    header = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    return (
        PNG_SIGNATURE
        + png_chunk(b"IHDR", header)
        + png_chunk(b"IDAT", zlib.compress(bytes(raw), 6))
        + png_chunk(b"IEND", b"")
    )


def summarize_fixtures(directory, entries):
    digests = {digest for _, digest, _ in entries}
    require(
        len(digests) == len(entries),
        f"fixture generator produced repeated image bytes under {directory}",
    )
    aggregate = hashlib.sha256()
    for name, digest, size in entries:
        aggregate.update(f"{name}\t{digest}\t{size}\n".encode("utf-8"))
    return {
        "path": str(directory),
        "count": len(entries),
        "bytes": sum(size for _, _, size in entries),
        "sha256": aggregate.hexdigest(),
        "first_sha256": entries[0][1] if entries else None,
        "last_sha256": entries[-1][1] if entries else None,
    }


def write_fixture_set(directory, indices, seed, width, height):
    directory.mkdir(parents=True, exist_ok=True)
    entries = []
    for index in indices:
        path = directory / f"bench-{index:06d}.png"
        data = make_png(seed, index, width, height)
        path.write_bytes(data)
        entries.append((path.name, sha256_bytes(data), len(data)))
    return entries


def create_fixtures(root, count, batch, seed, width, height):
    base = root / "datasets" / str(count)
    images = base / "images"
    batch_dir = base / "batch"
    print(f"[fixtures] assets={count} under {base}", flush=True)
    image_entries = write_fixture_set(
        images, range(1, count + 1), seed, width, height
    )
    batch_entries = write_fixture_set(
        batch_dir, range(count + 1, count + batch + 1), seed, width, height
    )
    return {
        "images": summarize_fixtures(images, image_entries),
        "batch": summarize_fixtures(batch_dir, batch_entries),
    }

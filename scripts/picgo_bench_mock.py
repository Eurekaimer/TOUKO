#!/usr/bin/env python3
"""Local-only TLS mock for the PicGo/TOUKO upload benchmark.

It serves the two remote surfaces the real CLIs talk to:

* ``https://api.github.com`` GitHub REST/Git Data API endpoints used by TOUKO's
  production GitHub adapter and by PicGo Core's built-in GitHub uploader.
* ``https://<account>.r2.cloudflarestorage.com`` path-style and virtual-host
  S3 requests used by TOUKO's R2 mirror and by the PicGo Cloudflare R2 plugin.

The server never accepts a connection from outside ``127.0.0.1``; the caller
runs it inside an isolated network namespace with only loopback enabled. Git
objects are written as real loose objects in a local bare repository, so a Git
clone/fetch of that repository observes the same commits the mock API returns.

All endpoints require a non-empty fake bearer/token header. No credential is
logged, stored in results or compared with a real secret.
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import socket
import ssl
import subprocess
import tempfile
import threading
import time
import zlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import unquote, urlsplit

DEFAULT_BRANCH = "main"
GITHUB_HOST = "api.github.com"
GIT_HOST = "github.com"
R2_ACCOUNT = "bench"
R2_BASE_HOST = f"{R2_ACCOUNT}.r2.cloudflarestorage.com"
R2_BUCKET = "touko-bench"
R2_VHOST = f"{R2_BUCKET}.{R2_BASE_HOST}"


class GitStore:
    """Minimal loose-object Git object database with a branch reference."""

    def __init__(self, repo_dir: Path):
        self.repo = Path(repo_dir)
        self.objects = self.repo / "objects"
        self.refs = self.repo / "refs" / "heads"
        self._lock = threading.RLock()

    def write_object(self, kind: str, payload: bytes) -> str:
        raw = f"{kind} {len(payload)}\0".encode("ascii") + payload
        sha = hashlib.sha1(raw).hexdigest()
        destination = self.objects / sha[:2] / sha[2:]
        if destination.exists():
            return sha
        destination.parent.mkdir(parents=True, exist_ok=True)
        fd, temporary = tempfile.mkstemp(dir=destination.parent, prefix=".tmp-obj-")
        try:
            with os.fdopen(fd, "wb") as handle:
                handle.write(zlib.compress(raw, 1))
            os.replace(temporary, destination)
        finally:
            if os.path.exists(temporary):
                os.unlink(temporary)
        return sha

    def read_object(self, sha: str) -> tuple[str, bytes]:
        if len(sha) != 40 or any(c not in "0123456789abcdef" for c in sha):
            raise KeyError("invalid object id")
        path = self.objects / sha[:2] / sha[2:]
        try:
            raw = zlib.decompress(path.read_bytes())
        except OSError as error:
            raise KeyError(f"missing object {sha}") from error
        header, separator, payload = raw.partition(b"\0")
        if not separator:
            raise ValueError("corrupt loose object")
        kind, length = header.decode("ascii").split(" ", 1)
        if int(length) != len(payload):
            raise ValueError("corrupt loose object length")
        return kind, payload

    def has_object(self, sha: str) -> bool:
        if len(sha) != 40:
            return False
        return (self.objects / sha[:2] / sha[2:]).is_file()

    def ref_path(self, branch: str) -> Path:
        return self.refs / branch

    def get_ref(self, branch: str = DEFAULT_BRANCH) -> str | None:
        path = self.ref_path(branch)
        try:
            value = path.read_text(encoding="ascii").strip()
        except OSError:
            return None
        return value or None

    def set_ref(self, branch: str, sha: str) -> None:
        with self._lock:
            path = self.ref_path(branch)
            path.parent.mkdir(parents=True, exist_ok=True)
            temporary = path.with_name(path.name + ".tmp")
            temporary.write_text(sha + "\n", encoding="ascii")
            os.replace(temporary, path)

    def parse_commit(self, sha: str) -> dict:
        kind, payload = self.read_object(sha)
        if kind != "commit":
            raise ValueError("not a commit")
        header, _, message = payload.decode("utf-8", "replace").partition("\n\n")
        tree = ""
        parents: list[str] = []
        for line in header.splitlines():
            if line.startswith("tree "):
                tree = line[5:].split()[0]
            elif line.startswith("parent "):
                parents.append(line[7:].split()[0])
        if not tree:
            raise ValueError("commit has no tree")
        return {"sha": sha, "tree": tree, "parents": parents, "message": message}

    def create_commit(self, tree: str, parents: list[str], message: str) -> str:
        timestamp = int(time.time())
        identity = f"Benchmark <benchmark@example.invalid> {timestamp} +0000"
        lines = [f"tree {tree}"]
        lines.extend(f"parent {parent}" for parent in parents)
        lines.extend([f"author {identity}", f"committer {identity}", ""])
        body = "\n".join(lines) + "\n" + (message if message.endswith("\n") else message + "\n")
        return self.write_object("commit", body.encode("utf-8"))

    def commit_tree(self, sha: str) -> str:
        return self.parse_commit(sha)["tree"]

    @staticmethod
    def parse_tree(payload: bytes) -> list[tuple[str, bytes, str]]:
        entries = []
        position = 0
        while position < len(payload):
            space = payload.index(b" ", position)
            mode = payload[position:space].decode("ascii")
            nul = payload.index(b"\0", space)
            name = payload[space + 1 : nul]
            sha = payload[nul + 1 : nul + 21].hex()
            if len(sha) != 40:
                raise ValueError("corrupt tree entry")
            entries.append((mode, name, sha))
            position = nul + 21
        return entries

    def flatten_tree(self, tree_sha: str, prefix: str = "") -> list[dict]:
        kind, payload = self.read_object(tree_sha)
        if kind != "tree":
            raise ValueError("not a tree")
        result = []
        for mode, raw_name, sha in self.parse_tree(payload):
            name = raw_name.decode("utf-8")
            path = prefix + name
            if mode in ("40000", "040000"):
                result.append({"path": path, "mode": "040000", "type": "tree", "sha": sha, "size": 0})
                result.extend(self.flatten_tree(sha, path + "/"))
            else:
                blob_kind, blob = self.read_object(sha)
                if blob_kind != "blob":
                    raise ValueError("tree points at non-blob")
                result.append({"path": path, "mode": mode, "type": "blob", "sha": sha, "size": len(blob)})
        return result

    def flatten_map(self, tree_sha: str) -> dict[str, tuple[str, str]]:
        return {
            entry["path"]: (entry["mode"], entry["sha"])
            for entry in self.flatten_tree(tree_sha)
            if entry["type"] == "blob"
        }

    def build_tree(self, blobs: dict[str, tuple[str, str]]) -> str:
        root: dict = {}
        for path, (mode, sha) in blobs.items():
            parts = path.split("/")
            if not path or any(part in ("", ".", "..") for part in parts):
                raise ValueError(f"invalid tree path {path!r}")
            node = root
            for part in parts[:-1]:
                child = node.setdefault(part, {})
                if not isinstance(child, dict):
                    raise ValueError(f"tree path conflict at {path!r}")
                node = child
            node[parts[-1]] = (mode, sha)

        def write_node(node: dict) -> str:
            encoded = []
            for name, value in node.items():
                raw_name = name.encode("utf-8")
                if isinstance(value, dict):
                    child_sha = write_node(value)
                    encoded.append((b"40000", raw_name, bytes.fromhex(child_sha)))
                else:
                    mode, sha = value
                    encoded.append((mode.encode("ascii"), raw_name, bytes.fromhex(sha)))
            encoded.sort(key=lambda item: item[1] + (b"/" if item[0] == b"40000" else b""))
            payload = b"".join(mode + b" " + name + b"\0" + sha for mode, name, sha in encoded)
            return self.write_object("tree", payload)

        return write_node(root)


def git_blob_sha(data: bytes) -> str:
    return hashlib.sha1(f"blob {len(data)}\0".encode("ascii") + data).hexdigest()


class MockState:
    def __init__(
        self,
        store: GitStore,
        baseline_sha: str,
        branch: str = DEFAULT_BRANCH,
        git_project_root: str | None = None,
        git_backend: str | None = None,
    ):
        self.store = store
        self.baseline_sha = baseline_sha
        self.branch = branch
        self.git_project_root = git_project_root
        self.git_backend = git_backend
        self.lock = threading.RLock()
        self.latency_s = 0.0
        self.s3_objects: dict[str, dict] = {}
        self._inflight = 0
        self.stats: dict = {}
        self.recent: list[dict] = []
        self.exceptions: list[str] = []
        self.reset_run(0.0, reset_remote=False)

    def reset_run(self, latency_ms: float, reset_remote: bool = True) -> None:
        with self.lock:
            self.latency_s = max(0.0, float(latency_ms)) / 1000.0
            if reset_remote:
                self.store.set_ref(self.branch, self.baseline_sha)
                self.s3_objects = {}
            self._inflight = 0
            self.stats = {
                "requests": 0,
                "by_kind": {},
                "statuses": {},
                "max_inflight": 0,
                "github_blobs_created": 0,
                "github_blob_bytes_in": 0,
                "github_contents_puts": 0,
                "github_contents_bytes_in": 0,
                "github_tree_creates": 0,
                "github_commit_creates": 0,
                "github_ref_updates": 0,
                "s3_puts": 0,
                "s3_put_bytes": 0,
                "s3_heads": 0,
                "s3_deletes": 0,
                "error_responses": 0,
            }
            self.exceptions = []

    def begin_request(self) -> None:
        with self.lock:
            self._inflight += 1
            if self._inflight > self.stats["max_inflight"]:
                self.stats["max_inflight"] = self._inflight

    def end_request(self, kind: str, method: str, path: str, status: int) -> None:
        with self.lock:
            self._inflight = max(0, self._inflight - 1)
            self.stats["requests"] += 1
            self.stats["by_kind"][kind] = self.stats["by_kind"].get(kind, 0) + 1
            key = str(status)
            self.stats["statuses"][key] = self.stats["statuses"].get(key, 0) + 1
            if status >= 400:
                self.stats["error_responses"] += 1
            self.recent.append({"method": method, "path": path, "status": status, "kind": kind})
            if len(self.recent) > 60:
                del self.recent[:-60]

    def note_blob(self, size: int) -> None:
        with self.lock:
            self.stats["github_blobs_created"] += 1
            self.stats["github_blob_bytes_in"] += size

    def note_contents(self, size: int) -> None:
        with self.lock:
            self.stats["github_contents_puts"] += 1
            self.stats["github_contents_bytes_in"] += size

    def note_tree(self) -> None:
        with self.lock:
            self.stats["github_tree_creates"] += 1

    def note_commit(self) -> None:
        with self.lock:
            self.stats["github_commit_creates"] += 1

    def note_ref_update(self) -> None:
        with self.lock:
            self.stats["github_ref_updates"] += 1

    def note_s3_put(self, key: str, data: bytes) -> None:
        with self.lock:
            self.stats["s3_puts"] += 1
            self.stats["s3_put_bytes"] += len(data)

    def note_s3_head(self) -> None:
        with self.lock:
            self.stats["s3_heads"] += 1

    def note_s3_delete(self) -> None:
        with self.lock:
            self.stats["s3_deletes"] += 1

    def snapshot_stats(self) -> dict:
        with self.lock:
            return json.loads(json.dumps(self.stats))

    def snapshot_s3(self) -> dict:
        with self.lock:
            return {key: dict(value) for key, value in self.s3_objects.items()}

    def record_exception(self, message: str) -> None:
        with self.lock:
            self.exceptions.append(message[:400])
            if len(self.exceptions) > 20:
                del self.exceptions[:-20]


class Response:
    def __init__(self, status: int, headers: dict[str, str] | None = None, body: bytes = b"", head_length: int | None = None):
        self.status = status
        self.headers = headers or {}
        self.body = body
        self.head_length = head_length


def json_response(status: int, value: object, headers: dict[str, str] | None = None) -> Response:
    body = json.dumps(value, separators=(",", ":")).encode("utf-8")
    merged = {"Content-Type": "application/json; charset=utf-8"}
    if headers:
        merged.update(headers)
    return Response(status, merged, body)


def s3_error_xml(status: int, code: str, message: str) -> Response:
    body = (
        '<?xml version="1.0" encoding="UTF-8"?>'
        f"<Error><Code>{code}</Code><Message>{message}</Message>"
        "<RequestId>benchmark</RequestId></Error>"
    ).encode("utf-8")
    return Response(status, {"Content-Type": "application/xml"}, body)


def require_github_auth(headers) -> Response | None:
    auth = (headers.get("Authorization") or "").strip()
    lower = auth.lower()
    if not ((lower.startswith("bearer ") or lower.startswith("token ")) and len(auth.split(None, 1)[1].strip()) > 0):
        return json_response(401, {"message": "Bad credentials"})
    return None


def github_handler(state: MockState, method: str, parsed, body: bytes, headers) -> Response:
    auth_error = require_github_auth(headers)
    if auth_error:
        return auth_error
    store = state.store
    path = unquote(parsed.path)
    segments = [segment for segment in path.split("/") if segment]
    if len(segments) < 3 or segments[0] != "repos":
        return json_response(404, {"message": "Not Found"})
    owner, repo = segments[1], segments[2]
    if owner != "bench" or repo != "repo":
        return json_response(404, {"message": "Not Found"})
    rest = segments[3:]

    if method == "GET" and rest == []:
        return json_response(200, {
            "id": 1,
            "name": repo,
            "full_name": f"{owner}/{repo}",
            "default_branch": state.branch,
            "private": True,
            "permissions": {"admin": False, "push": True, "pull": True},
        })

    if rest[:1] == ["contents"] and method == "PUT" and len(rest) >= 2:
        return github_contents_put(state, rest[1:], body, headers)

    if not rest or rest[0] != "git":
        return json_response(404, {"message": "Not Found"})
    if len(rest) < 2:
        return json_response(404, {"message": "Not Found"})
    resource = rest[1]

    if method == "GET" and resource == "ref" and rest[2] == "heads" and len(rest) >= 4:
        branch = "/".join(rest[3:])
        sha = store.get_ref(branch)
        if not sha:
            return json_response(404, {"message": "Not Found"})
        return json_response(200, {
            "ref": f"refs/heads/{branch}",
            "object": {"sha": sha, "type": "commit"},
        })

    if method == "PATCH" and resource == "refs" and rest[2] == "heads" and len(rest) >= 4:
        branch = "/".join(rest[3:])
        try:
            payload = json.loads(body.decode("utf-8"))
            new_sha = payload["sha"]
            if not store.has_object(new_sha):
                return json_response(422, {"message": "Object does not exist"})
        except (ValueError, KeyError, TypeError):
            return json_response(422, {"message": "Invalid request"})
        with store._lock:
            store.set_ref(branch, new_sha)
        state.note_ref_update()
        return json_response(200, {"ref": f"refs/heads/{branch}", "object": {"sha": new_sha, "type": "commit"}})

    if method == "GET" and resource == "commits" and len(rest) >= 3:
        try:
            commit = store.parse_commit(rest[2])
        except (KeyError, ValueError):
            return json_response(404, {"message": "Not Found"})
        return json_response(200, {
            "sha": commit["sha"],
            "tree": {"sha": commit["tree"]},
            "parents": [{"sha": parent} for parent in commit["parents"]],
            "message": commit["message"],
        })

    if method == "GET" and resource == "trees" and len(rest) >= 3:
        tree_sha = rest[2]
        recursive = parsed.query.lower() in ("recursive=1", "recursive=true")
        try:
            if recursive:
                entries = store.flatten_tree(tree_sha)
            else:
                kind, payload = store.read_object(tree_sha)
                if kind != "tree":
                    raise ValueError("not a tree")
                entries = []
                for mode, raw_name, sha in store.parse_tree(payload):
                    path_name = raw_name.decode("utf-8")
                    if mode in ("40000", "040000"):
                        entries.append({"path": path_name, "mode": "040000", "type": "tree", "sha": sha, "size": 0})
                    else:
                        entries.append({"path": path_name, "mode": mode, "type": "blob", "sha": sha, "size": len(store.read_object(sha)[1])})
        except (KeyError, ValueError):
            return json_response(404, {"message": "Not Found"})
        return json_response(200, {"sha": tree_sha, "tree": entries, "truncated": False})

    if method == "GET" and resource == "blobs" and len(rest) >= 3:
        try:
            kind, payload = store.read_object(rest[2])
            if kind != "blob":
                raise ValueError("not a blob")
        except (KeyError, ValueError):
            return json_response(404, {"message": "Not Found"})
        return Response(200, {"Content-Type": "application/octet-stream"}, payload)

    if method == "POST" and resource == "blobs":
        try:
            payload = json.loads(body.decode("utf-8"))
            if payload.get("encoding", "base64") != "base64":
                raise ValueError("only base64 supported")
            data = base64.b64decode(payload["content"], validate=True)
        except (ValueError, KeyError, TypeError):
            return json_response(422, {"message": "Invalid blob payload"})
        sha = store.write_object("blob", data)
        state.note_blob(len(data))
        return json_response(201, {"sha": sha})

    if method == "POST" and resource == "trees":
        try:
            payload = json.loads(body.decode("utf-8"))
            base = payload.get("base_tree")
            mapping = store.flatten_map(base) if base else {}
            for item in payload.get("tree", []):
                item_path = item.get("path", "")
                sha = item.get("sha")
                if sha:
                    if not store.has_object(sha):
                        raise ValueError("missing blob")
                    mapping[item_path] = (item.get("mode", "100644"), sha)
                else:
                    mapping.pop(item_path, None)
            new_sha = store.build_tree(mapping)
        except (ValueError, KeyError, TypeError):
            return json_response(422, {"message": "Invalid tree payload"})
        state.note_tree()
        return json_response(201, {"sha": new_sha})

    if method == "POST" and resource == "commits":
        try:
            payload = json.loads(body.decode("utf-8"))
            tree = payload["tree"]
            parents = list(payload.get("parents") or [])
            message = str(payload.get("message") or "")
            if not store.has_object(tree) or any(not store.has_object(parent) for parent in parents):
                raise ValueError("missing object")
            sha = store.create_commit(tree, parents, message)
        except (ValueError, KeyError, TypeError):
            return json_response(422, {"message": "Invalid commit payload"})
        state.note_commit()
        return json_response(201, {"sha": sha})

    return json_response(404, {"message": "Not Found"})


def github_contents_put(state: MockState, path_segments: list[str], body: bytes, headers) -> Response:
    store = state.store
    try:
        payload = json.loads(body.decode("utf-8"))
        raw_content = payload["content"]
        data = base64.b64decode(raw_content, validate=True)
        branch = payload.get("branch") or state.branch
        message = str(payload.get("message") or "Upload by PicGo")
    except (ValueError, KeyError, TypeError):
        return json_response(422, {"message": "Invalid contents payload"})
    file_path = "/".join(path_segments)
    if not file_path:
        return json_response(422, {"message": "Invalid path"})
    with store._lock:
        head = store.get_ref(branch)
        if not head:
            return json_response(409, {"message": "Repository is empty"})
        try:
            tree = store.commit_tree(head)
            mapping = store.flatten_map(tree)
        except (KeyError, ValueError):
            return json_response(500, {"message": "Corrupt repository"})
        blob_sha = store.write_object("blob", data)
        mapping[file_path] = ("100644", blob_sha)
        new_tree = store.build_tree(mapping)
        new_commit = store.create_commit(new_tree, [head], message)
        store.set_ref(branch, new_commit)
    state.note_contents(len(data))
    state.note_tree()
    state.note_commit()
    state.note_ref_update()
    name = file_path.rsplit("/", 1)[-1]
    return json_response(200, {
        "content": {
            "name": name,
            "path": file_path,
            "sha": blob_sha,
            "size": len(data),
            "type": "file",
            "download_url": f"https://raw.githubusercontent.com/bench/repo/{branch}/{file_path}",
        },
        "commit": {"sha": new_commit, "message": message},
    })


def s3_parse_target(host: str, path: str) -> tuple[str, str]:
    decoded = unquote(path.lstrip("/"))
    if host == R2_VHOST:
        return R2_BUCKET, decoded
    if host == R2_BASE_HOST:
        if "/" in decoded:
            bucket, key = decoded.split("/", 1)
            return bucket, key
        return decoded, ""
    if host.endswith("." + R2_BASE_HOST):
        bucket = host[: -len("." + R2_BASE_HOST)]
        return bucket, decoded
    raise KeyError("unknown host")


def s3_handler(state: MockState, method: str, parsed, body: bytes, headers, host: str) -> Response:
    try:
        bucket, key = s3_parse_target(host, parsed.path)
    except KeyError:
        return s3_error_xml(400, "InvalidRequest", "Unknown endpoint")
    if bucket != R2_BUCKET:
        return s3_error_xml(404, "NoSuchBucket", "Bucket not found")

    if method == "HEAD":
        if not key:
            return Response(200, {}, b"", head_length=0)
        state.note_s3_head()
        with state.lock:
            stored = state.s3_objects.get(key)
        if not stored:
            return Response(404, {}, b"", head_length=0)
        response_headers = {
            "Content-Type": "application/octet-stream",
            "Content-Length": str(stored["size"]),
            "ETag": f'"{stored["md5"]}"',
            "Last-Modified": "Mon, 01 Jan 2024 00:00:00 GMT",
        }
        for name, value in stored.get("metadata", {}).items():
            response_headers[f"x-amz-meta-{name}"] = value
        return Response(200, response_headers, b"", head_length=stored["size"])

    if method == "PUT":
        if not key:
            return s3_error_xml(400, "InvalidRequest", "Missing object key")
        with state.lock:
            existing = state.s3_objects.get(key)
        if_none = headers.get("If-None-Match")
        if if_none and if_none.strip() == "*" and existing:
            return s3_error_xml(412, "PreconditionFailed", "Object already exists")
        if_match = headers.get("If-Match")
        if if_match and existing and if_match.strip().strip('"') != existing["md5"]:
            return s3_error_xml(412, "PreconditionFailed", "ETag mismatch")
        data = decode_aws_chunked(body) if "aws-chunked" in (headers.get("Content-Encoding") or "").lower() else body
        metadata = {}
        for name, value in headers.items():
            lower = name.lower()
            if lower.startswith("x-amz-meta-"):
                metadata[lower[len("x-amz-meta-") :]] = value
        md5 = hashlib.md5(data).hexdigest()
        with state.lock:
            state.s3_objects[key] = {
                "size": len(data),
                "sha256": hashlib.sha256(data).hexdigest(),
                "md5": md5,
                "body": data,
                "metadata": metadata,
            }
        state.note_s3_put(key, data)
        return Response(200, {"ETag": f'"{md5}"', "Content-Length": "0"})

    if method == "GET":
        with state.lock:
            stored = state.s3_objects.get(key)
        if not stored:
            return s3_error_xml(404, "NoSuchKey", "Not found")
        response_headers = {
            "Content-Type": "application/octet-stream",
            "ETag": f'"{stored["md5"]}"',
            "Last-Modified": "Mon, 01 Jan 2024 00:00:00 GMT",
        }
        return Response(200, response_headers, stored.get("body", b""))

    if method == "DELETE":
        state.note_s3_delete()
        with state.lock:
            state.s3_objects.pop(key, None)
        return Response(204, {"Content-Length": "0"})

    return s3_error_xml(405, "MethodNotAllowed", "Method not allowed")


def git_http_handler(state: MockState, method: str, parsed, body: bytes, headers) -> Response:
    """Serve read-only Git smart HTTP through the real git http-backend CGI."""
    if method not in ("GET", "POST"):
        return Response(405, {"Content-Type": "text/plain"}, b"method not allowed")
    if state.git_project_root is None or state.git_backend is None:
        return Response(500, {"Content-Type": "text/plain"}, b"git backend not configured")
    path = unquote(parsed.path)
    if not (path.startswith("/bench/repo.git/info/refs") or path.startswith("/bench/repo.git/git-upload-pack")):
        return Response(404, {"Content-Type": "text/plain"}, b"not found")
    if "git-receive-pack" in (parsed.query or "") or "git-receive-pack" in path:
        return Response(403, {"Content-Type": "text/plain"}, b"push disabled")
    env = {
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
        "HOME": os.environ.get("HOME", "/tmp"),
        "TMPDIR": os.environ.get("TMPDIR", "/tmp"),
        "LANG": "C.UTF-8",
        "LC_ALL": "C.UTF-8",
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_CONFIG_GLOBAL": os.devnull,
        "GIT_TERMINAL_PROMPT": "0",
        "GIT_HTTP_EXPORT_ALL": "1",
        "GIT_PROJECT_ROOT": state.git_project_root,
        "PATH_INFO": path,
        "QUERY_STRING": parsed.query or "",
        "REQUEST_METHOD": method,
        "CONTENT_TYPE": headers.get("Content-Type") or "",
        "CONTENT_LENGTH": str(len(body)),
        "REMOTE_ADDR": "127.0.0.1",
        "SERVER_PROTOCOL": "HTTP/1.1",
        "GATEWAY_INTERFACE": "CGI/1.1",
    }
    git_protocol = headers.get("Git-Protocol")
    if git_protocol:
        env["HTTP_GIT_PROTOCOL"] = git_protocol
    try:
        proc = subprocess.run(
            [state.git_backend],
            input=body,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=60,
            check=False,
        )
    except (OSError, subprocess.SubprocessError) as error:
        return Response(500, {"Content-Type": "text/plain"}, f"git backend error: {error}".encode())
    if proc.stderr:
        state.record_exception("git http-backend stderr: " + proc.stderr.decode("utf-8", "replace")[:300])
    raw = proc.stdout
    separator = b"\r\n\r\n" if b"\r\n\r\n" in raw else b"\n\n"
    if separator not in raw:
        return Response(502, {"Content-Type": "text/plain"}, b"invalid CGI response")
    head, response_body = raw.split(separator, 1)
    status = 200
    response_headers = {}
    for line in head.decode("latin-1").splitlines():
        if ":" not in line:
            continue
        name, value = line.split(":", 1)
        name = name.strip()
        value = value.strip()
        if name.lower() == "status":
            try:
                status = int(value.split()[0])
            except ValueError:
                status = 200
        elif name.lower() != "content-length":
            if name.lower() == "content-type" and ";" not in value:
                value = value + "; charset=utf-8" if value.startswith("text/") else value
            response_headers[name] = value
    return Response(status, response_headers, response_body)


def classify_request(host: str, method: str, path: str) -> str:
    if host == GIT_HOST:
        return "git_http"
    if host == GITHUB_HOST:
        if "/contents/" in path and method == "PUT":
            return "github_contents_put"
        if path.endswith("/git/blobs") and method == "POST":
            return "github_blob_create"
        if "/git/blobs/" in path and method == "GET":
            return "github_blob_get"
        if path.endswith("/git/trees") and method == "POST":
            return "github_tree_create"
        if "/git/trees/" in path and method == "GET":
            return "github_tree_get"
        if path.endswith("/git/commits") and method == "POST":
            return "github_commit_create"
        if "/git/commits/" in path and method == "GET":
            return "github_commit_get"
        if "/git/ref/heads/" in path and method == "GET":
            return "github_ref_get"
        if "/git/refs/heads/" in path and method == "PATCH":
            return "github_ref_update"
        if method == "GET" and path.count("/") == 3:
            return "github_repo_get"
        return "github_other"
    if host.endswith("r2.cloudflarestorage.com"):
        if method == "PUT":
            return "s3_put"
        if method == "GET":
            return "s3_get"
        if method == "DELETE":
            return "s3_delete"
        if method == "HEAD":
            return "s3_head"
        return "s3_other"
    return "unknown"


def decode_aws_chunked(data: bytes) -> bytes:
    result = bytearray()
    position = 0
    while position < len(data):
        line_end = data.find(b"\r\n", position)
        if line_end < 0:
            break
        header = data[position:line_end].split(b";", 1)[0].strip()
        if not header:
            break
        size = int(header, 16)
        position = line_end + 2
        if size == 0:
            break
        result.extend(data[position : position + size])
        position += size + 2
    return bytes(result)


class RequestHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "BenchmarkMock/1"
    sys_version = ""
    disable_nagle_algorithm = True

    def setup(self):
        self.request = self.server.ssl_context.wrap_socket(self.request, server_side=True)
        super().setup()

    def log_message(self, fmt, *args):
        return

    def do_GET(self):
        self._serve()

    def do_HEAD(self):
        self._serve()

    def do_POST(self):
        self._serve()

    def do_PUT(self):
        self._serve()

    def do_PATCH(self):
        self._serve()

    def do_DELETE(self):
        self._serve()

    def _read_body(self) -> bytes:
        transfer = (self.headers.get("Transfer-Encoding") or "").lower()
        if "chunked" in transfer:
            chunks = bytearray()
            while True:
                line = self.rfile.readline()
                if not line:
                    break
                size_text = line.strip().split(b";", 1)[0]
                size = int(size_text, 16)
                if size == 0:
                    while True:
                        trailer = self.rfile.readline()
                        if trailer in (b"\r\n", b"\n", b""):
                            break
                    break
                chunks.extend(self.rfile.read(size))
                self.rfile.read(2)
            body = bytes(chunks)
        else:
            length = int(self.headers.get("Content-Length") or 0)
            body = self.rfile.read(length) if length > 0 else b""
        return body

    def _serve(self):
        state: MockState = self.server.state
        host = (self.headers.get("Host") or "").split(":")[0].lower()
        try:
            body = self._read_body()
        except Exception as error:  # malformed request body
            state.record_exception(f"body read: {error}")
            self._send(Response(400, {"Content-Type": "text/plain"}, b"bad request"))
            return
        parsed = urlsplit(self.path)
        kind = classify_request(host, self.command, unquote(parsed.path))
        state.begin_request()
        response = None
        try:
            if state.latency_s > 0:
                time.sleep(state.latency_s)
            if host == GITHUB_HOST:
                response = github_handler(state, self.command, parsed, body, self.headers)
            elif host == GIT_HOST:
                response = git_http_handler(state, self.command, parsed, body, self.headers)
            elif host.endswith("r2.cloudflarestorage.com"):
                response = s3_handler(state, self.command, parsed, body, self.headers, host)
            else:
                response = Response(404, {"Content-Type": "text/plain"}, b"unknown host")
        except Exception as error:
            state.record_exception(f"{self.command} {parsed.path}: {type(error).__name__}: {error}")
            response = Response(500, {"Content-Type": "text/plain"}, b"internal error")
        finally:
            if response is None:
                response = Response(500, {"Content-Type": "text/plain"}, b"internal error")
        try:
            self._send(response)
        except (BrokenPipeError, ConnectionResetError, ssl.SSLError):
            pass
        finally:
            state.end_request(kind, self.command, parsed.path, response.status)

    def _send(self, response: Response) -> None:
        self.send_response(response.status)
        for name, value in response.headers.items():
            if name.lower() == "content-length":
                continue
            self.send_header(name, value)
        if self.command == "HEAD":
            length = response.head_length if response.head_length is not None else len(response.body)
            self.send_header("Content-Length", str(length))
            self.end_headers()
            return
        self.send_header("Content-Length", str(len(response.body)))
        self.end_headers()
        if response.body:
            self.wfile.write(response.body)


class MockServer(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True
    request_queue_size = 128

    def __init__(self, address, ssl_context: ssl.SSLContext, state: MockState):
        self.ssl_context = ssl_context
        self.state = state
        super().__init__(address, RequestHandler)

    def get_request(self):
        sock, address = super().get_request()
        try:
            sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        except OSError:
            pass
        return sock, address

    def handle_error(self, request, client_address):
        return


def start_server(state: MockState, certfile: Path, keyfile: Path, host: str = "127.0.0.1", port: int = 443) -> tuple[MockServer, threading.Thread]:
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    context.load_cert_chain(str(certfile), str(keyfile))
    server = MockServer((host, port), context, state)
    thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)
    thread.start()
    return server, thread

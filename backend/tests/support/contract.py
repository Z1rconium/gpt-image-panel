from __future__ import annotations

import base64
from contextlib import contextmanager
from datetime import datetime, timezone
import hashlib
import io
import json
import os
from pathlib import Path
import socket
import sqlite3
import subprocess
import time
import zipfile
from typing import Any

import httpx
from PIL import Image
import pytest

PNG_BYTES = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="
)
JPEG_BYTES = base64.b64decode(
    "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHRofHh0aHBwgJC4nICIsIxwcKDcpLDAxNDQ0Hyc5PTgyPC4zNDL/2wBDAQkJCQwLDBgNDRgyIRwhMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjIyMjL/wAARCAABAAEDASIAAhEBAxEB/8QAHwAAAQUBAQEBAQEAAAAAAAAAAAECAwQFBgcICQoL/8QAtRAAAgEDAwIEAwUFBAQAAAF9AQIDAAQRBRIhMUEGE1FhByJxFDKBkaEII0KxwRVS0fAkM2JyggkKFhcYGRolJicoKSo0NTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqDhIWGh4iJipKTlJWWl5iZmqKjpKWmp6ipqrKztLW2t7i5usLDxMXGx8jJytLT1NXW19jZ2uHi4+Tl5ufo6erx8vP09fb3+Pn6/8QAHwEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoL/8QAtREAAgECBAQDBAcFBAQAAQJ3AAECAxEEBSExBhJBUQdhcRMiMoEIFEKRobHBCSMzUvAVYnLRChYkNOEl8RcYGRomJygpKjU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6goOEhYaHiImKkpOUlZaXmJmaoqOkpaanqKmqsrO0tba3uLm6wsPExcbHyMnK0tPU1dbX2Nna4uPk5ebn6Onq8vP09fb3+Pn6/9oADAMBAAIRAxEAPwDi6KKK+ZP3E//Z"
)
CSRF_SOURCE_HEADERS = {"origin", "referer", "sec-fetch-site"}
CSRF_PROTECTED_TEST_METHODS = {"POST", "PUT", "PATCH", "DELETE"}

_ACTIVE_RUNTIME: dict[str, Path] = {}


class _CsrfTestClient:
    def __init__(
        self,
        client: httpx.Client,
        *,
        origin: str,
        images_dir: Path,
        thumbnails_dir: Path,
        masks_dir: Path,
        data_dir: Path,
        database_file: Path,
    ):
        self._client = client
        self._origin = origin
        self.images_dir = images_dir
        self.thumbnails_dir = thumbnails_dir
        self.masks_dir = masks_dir
        self.data_dir = data_dir
        self.database_file = database_file

    def __getattr__(self, name: str):
        return getattr(self._client, name)

    def _with_default_origin(self, method: str, kwargs: dict[str, Any]) -> dict[str, Any]:
        if method.upper() not in CSRF_PROTECTED_TEST_METHODS:
            return kwargs

        headers = dict(kwargs.get("headers") or {})
        if not any(name.lower() in CSRF_SOURCE_HEADERS for name in headers):
            headers["Origin"] = self._origin
            kwargs["headers"] = headers
        return kwargs

    def request(self, method: str, url: str, **kwargs: Any):
        return self._client.request(
            method,
            url,
            **self._with_default_origin(method, kwargs),
        )

    def get(self, url: str, **kwargs: Any):
        return self._client.get(url, **kwargs)

    def post(self, url: str, **kwargs: Any):
        return self.request("POST", url, **kwargs)

    def put(self, url: str, **kwargs: Any):
        return self.request("PUT", url, **kwargs)

    def patch(self, url: str, **kwargs: Any):
        return self.request("PATCH", url, **kwargs)

    def delete(self, url: str, **kwargs: Any):
        return self.request("DELETE", url, **kwargs)


def resolve_go_backend_bin() -> Path:
    repo_root = Path(__file__).resolve().parents[3]
    env_bin = os.getenv("GO_BACKEND_BIN", "").strip()
    if env_bin:
        p = Path(env_bin)
        if p.is_file():
            return p
        pytest.fail(f"GO_BACKEND_BIN does not exist: {p}")

    for candidate in (
        repo_root / "backend-go" / "bin" / "gpt-image-panel-testhooks",
        repo_root / "backend-go" / "bin" / "gpt-image-panel",
    ):
        if candidate.is_file():
            return candidate
    pytest.fail(
        "Compiled Go binary not found; build backend-go/bin/gpt-image-panel-testhooks or set GO_BACKEND_BIN"
    )


def _free_localhost_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


@contextmanager
def _go_test_client(tmp_path: Path, upstream_base_url: str | None = None, *, with_process=False):
    bin_path = resolve_go_backend_bin()

    images_dir = tmp_path / "images"
    data_dir = tmp_path / "data"
    thumbs_dir = images_dir / "thumbs"
    masks_dir = images_dir / "masks"
    for directory in (images_dir, data_dir, thumbs_dir, masks_dir):
        directory.mkdir(parents=True, exist_ok=True)
    database_file = data_dir / "app.sqlite3"

    prev_runtime = dict(_ACTIVE_RUNTIME)
    _ACTIVE_RUNTIME.update(
        {
            "images_dir": images_dir,
            "thumbnails_dir": thumbs_dir,
            "masks_dir": masks_dir,
            "data_dir": data_dir,
            "database_file": database_file,
        }
    )

    repo_root = Path(__file__).resolve().parents[3]
    port = _free_localhost_port()
    base_url = f"http://127.0.0.1:{port}"
    env = os.environ.copy()
    env.update(
        {
            "PROJECT_ROOT": str(repo_root),
            "GRANIAN_HOST": "127.0.0.1",
            "GRANIAN_PORT": str(port),
            "IMAGES_DIR": str(images_dir),
            "THUMBNAILS_DIR": str(thumbs_dir),
            "MASKS_DIR": str(masks_dir),
            "DATA_DIR": str(data_dir),
            "DATABASE_FILE": str(database_file),
            "ALLOW_UNAUTHENTICATED": "true",
            "ACCESS_KEY": "",
            "ACCESS_KEY_COOKIE_NAME": "gpt_image_access",
            "ACCESS_COOKIE_SECURE": "false",
            "CSRF_ORIGIN_CHECK_ENABLED": "true",
            "ENABLE_METRICS": "false",
            "TRUST_PROXY_HEADERS": "false",
            "GITHUB_REPO": "Z1rconium/gpt-image-linux",
            "ALLOW_LEGACY_ENV_REFS": "true",
            "TEST_DEFAULT_API_KEY": "default-key",
            "TEST_OPENAI_API_KEY": "env-secret",
            "TEST_PROMPT_OPTIMIZER_API_KEY": "optimizer-key",
            "TEST_UPSTREAM_PROXY_URL": "socks5://user:secret@127.0.0.1:1080",
            "TEST_WEBHOOK_URL": "https://hooks.example.com/services/top-secret?token=hidden",
            "TEST_R2_ACCESS_KEY_ID": "r2-access-key",
            "TEST_R2_SECRET_ACCESS_KEY": "r2-secret-key",
            "TEST_NODEIMAGE_API_KEY": "nodeimage-api-key",
            "DEFAULT_API_URL": "https://api.example.com",
            "DEFAULT_API_KEY": "${TEST_DEFAULT_API_KEY}",
            "DEFAULT_API_PATH": "/v1/images/generations",
            "DEFAULT_RESPONSES_MODEL": "gpt-5.4",
            "AI_ASSISTANT_ENABLED": "true",
            "WEBHOOK_SIGNING_SECRET": "webhook-secret-for-tests-32-bytes!!",
        }
    )
    if upstream_base_url:
        env["GO_TEST_REWRITE_EXAMPLE_HOSTS"] = "1"
        env["GO_TEST_UPSTREAM_ORIGIN"] = upstream_base_url
        env["GO_TEST_WEBHOOK_ORIGIN"] = upstream_base_url

    proc = subprocess.Popen(
        [str(bin_path), "serve"],
        cwd=str(repo_root),
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    try:
        deadline = time.monotonic() + 20.0
        with httpx.Client(base_url=base_url, timeout=10.0) as http_client:
            while time.monotonic() < deadline:
                if proc.poll() is not None:
                    stderr = proc.stderr.read().decode("utf-8", errors="replace") if proc.stderr else ""
                    raise RuntimeError(f"Go backend exited early ({proc.returncode}): {stderr}")
                try:
                    resp = http_client.get("/health")
                    if resp.status_code == 200:
                        break
                except httpx.HTTPError:
                    pass
                time.sleep(0.05)
            else:
                raise TimeoutError(f"Go backend did not become healthy at {base_url}/health within 20s")
            client = _CsrfTestClient(
                http_client,
                origin=base_url,
                images_dir=images_dir,
                thumbnails_dir=thumbs_dir,
                masks_dir=masks_dir,
                data_dir=data_dir,
                database_file=database_file,
            )
            yield (client, proc) if with_process else client
    finally:
        if proc.poll() is None:
            proc.terminate()
        try:
            proc.wait(timeout=5.0)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=2.0)
        _ACTIVE_RUNTIME.clear()
        _ACTIVE_RUNTIME.update(prev_runtime)


def _utc_now_iso() -> str:
    return datetime.now(timezone.utc).isoformat()


def _probe_dimensions(raw: bytes) -> tuple[int | None, int | None]:
    if raw.lstrip().startswith(b"<svg"):
        return 1024, 1024
    try:
        with Image.open(io.BytesIO(raw)) as img:
            w, h = img.size
            return int(w), int(h)
    except Exception:
        return None, None


def _fake_gallery_entry(
    image_id: str,
    prompt: str,
    size: str,
    filename: str,
    *,
    image_bytes: bytes = PNG_BYTES,
    metadata: dict[str, Any] | None = None,
) -> dict[str, Any]:
    images_dir = _ACTIVE_RUNTIME.get("images_dir")
    database_file = _ACTIVE_RUNTIME.get("database_file")
    if not images_dir or not database_file:
        raise RuntimeError("_fake_gallery_entry requires an active Go client fixture")

    dest = images_dir / filename
    dest.parent.mkdir(parents=True, exist_ok=True)
    dest.write_bytes(image_bytes)

    meta = {
        "model": "gpt-image-2",
        "quality": "auto",
        "output_format": "png",
        "n": 1,
        "api_path": "/v1/images/generations",
        "api_preset_name": "Default",
    }
    if metadata:
        meta.update(metadata)

    now = _utc_now_iso()
    width, height = _probe_dimensions(image_bytes)
    sha256_hex = hashlib.sha256(image_bytes).hexdigest()

    conn = sqlite3.connect(str(database_file), timeout=10.0)
    conn.row_factory = sqlite3.Row
    try:
        conn.execute("PRAGMA foreign_keys = ON")
        conn.execute("BEGIN IMMEDIATE")
        max_row = conn.execute("SELECT COALESCE(MAX(sort_seq), 0) AS max_seq FROM gallery_entries").fetchone()
        sort_seq = int(max_row["max_seq"]) + 1
        conn.execute(
            """
            INSERT INTO gallery_entries (
                id, prompt, size, filename, created_at, completed_at,
                image_width, image_height, model, quality, output_format,
                n, api_path, api_preset_name, favorite, bytes, sha256, sort_seq
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
            """,
            (
                image_id,
                prompt,
                size,
                filename,
                now,
                now,
                width,
                height,
                meta.get("model"),
                meta.get("quality"),
                meta.get("output_format"),
                meta.get("n"),
                meta.get("api_path"),
                meta.get("api_preset_name"),
                len(image_bytes),
                sha256_hex,
                sort_seq,
            ),
        )
        for kind, col in (("model", "model"), ("preset", "api_preset_name"), ("size", "size")):
            val = str(meta.get(col) if col != "size" else size or "").strip()
            if val:
                conn.execute(
                    """
                    INSERT INTO gallery_filter_options (kind, value, ref_count, updated_at)
                    VALUES (?, ?, 1, ?)
                    ON CONFLICT(kind, value) DO UPDATE SET
                        ref_count = ref_count + 1,
                        updated_at = excluded.updated_at
                    """,
                    (kind, val, now),
                )
        conn.execute(
            """
            INSERT INTO gallery_meta (key, value) VALUES ('gallery_version', 1)
            ON CONFLICT(key) DO UPDATE SET value = value + 1
            """
        )
        conn.execute("DELETE FROM gallery_page_anchors")
        conn.commit()
    finally:
        conn.close()

    return {
        "id": image_id,
        "prompt": prompt,
        "size": size,
        "filename": filename,
        "created_at": now,
        "image_width": width,
        "image_height": height,
        "bytes": len(image_bytes),
        "sha256": sha256_hex,
    }


def _wait_for_job(client: Any, job_id: str, timeout: float = 10.0) -> dict[str, Any]:
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        resp = client.get(f"/api/generate/{job_id}")
        assert resp.status_code == 200, resp.text
        last = resp.json()
        if last["status"] in {
            "success",
            "partial_failure",
            "error",
            "cancelled",
            "interrupted",
            "upstream_error",
        }:
            return last
        time.sleep(0.05)
    raise AssertionError(f"job {job_id} did not finish: {last}")


def _wait_for_gallery_export_job(client: Any, job_id: str, timeout: float = 10.0) -> dict[str, Any]:
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        resp = client.get(f"/api/gallery/export-jobs/{job_id}")
        assert resp.status_code == 200, resp.text
        last = resp.json()
        if last["status"] in {"success", "error"}:
            return last
        time.sleep(0.05)
    raise AssertionError(f"gallery export job {job_id} did not finish: {last}")


def _wait_for_gallery_import_job(client: Any, job_id: str, timeout: float = 10.0) -> dict[str, Any]:
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        resp = client.get(f"/api/gallery/import-jobs/{job_id}")
        assert resp.status_code == 200, resp.text
        last = resp.json()
        if last["status"] in {"success", "error"}:
            return last
        time.sleep(0.05)
    raise AssertionError(f"gallery import job {job_id} did not finish: {last}")


def _post_import_archive(client: Any, archive_bytes: bytes):
    return client.post(
        "/api/import",
        files={"archive": ("archive.zip", archive_bytes, "application/zip")},
    )


def _settings_payload(settings: dict[str, Any], **overrides: Any) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "active_preset_id": settings["active_preset_id"],
        "preset_name": "Primary",
        "api_url": "https://api.example.com",
        "api_key": None,
        "api_path": settings["api_path"],
        "default_model": settings["default_model"],
    }
    payload.update(overrides)
    return payload


__all__ = [
    "JPEG_BYTES",
    "PNG_BYTES",
    "_CsrfTestClient",
    "_fake_gallery_entry",
    "_go_test_client",
    "_post_import_archive",
    "_settings_payload",
    "_wait_for_gallery_export_job",
    "_wait_for_gallery_import_job",
    "_wait_for_job",
    "resolve_go_backend_bin",
]

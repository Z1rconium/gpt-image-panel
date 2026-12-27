"""v3.0.0 standalone Go cutover, CLI, and deployment compatibility contract tests."""

from __future__ import annotations

import json
import os
from pathlib import Path
import socket
import sqlite3
import subprocess
import time

import httpx
import pytest

from backend.tests.support.contract import resolve_go_backend_bin


def _resolve_python_shim_bin() -> Path:
    repo_root = Path(__file__).resolve().parents[2]
    env_bin = os.getenv("GO_PYTHON_SHIM_BIN", "").strip()
    if env_bin:
        p = Path(env_bin)
        if p.is_file():
            return p
        pytest.fail(f"GO_PYTHON_SHIM_BIN does not exist: {p}")
    candidate = repo_root / "backend-go" / "bin" / "python"
    if candidate.is_file():
        return candidate
    pytest.fail("Compiled Go python shim not found at backend-go/bin/python")


def _free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def test_migrate_cli_is_idempotent_and_initializes_schema_44(tmp_path):
    bin_path = resolve_go_backend_bin()
    repo_root = Path(__file__).resolve().parents[2]
    data_dir = tmp_path / "data"
    images_dir = tmp_path / "images"
    env = os.environ.copy()
    env.update(
        {
            "PROJECT_ROOT": str(repo_root),
            "DATA_DIR": str(data_dir),
            "DATABASE_FILE": str(data_dir / "app.sqlite3"),
            "IMAGES_DIR": str(images_dir),
            "THUMBNAILS_DIR": str(images_dir / "thumbs"),
            "MASKS_DIR": str(images_dir / "masks"),
            "ALLOW_UNAUTHENTICATED": "true",
        }
    )

    first = subprocess.run([str(bin_path), "migrate"], cwd=str(repo_root), env=env, capture_output=True, text=True)
    assert first.returncode == 0, first.stderr
    # Simulate a v44 installation created before periodic admission cleanup.
    with sqlite3.connect(str(data_dir / "app.sqlite3")) as conn:
        conn.execute("DROP INDEX idx_agent_admission_ledger_created")
    second = subprocess.run([str(bin_path), "migrate"], cwd=str(repo_root), env=env, capture_output=True, text=True)
    assert second.returncode == 0, second.stderr

    conn = sqlite3.connect(str(data_dir / "app.sqlite3"))
    try:
        versions = [r[0] for r in conn.execute("SELECT version FROM schema_migrations ORDER BY version").fetchall()]
        assert versions == list(range(1, 45))
        assert [row[2] for row in conn.execute("PRAGMA index_info(idx_agent_admission_ledger_created)")] == ["created_at"]
    finally:
        conn.close()


def test_healthcheck_cli_shim_and_granian_compat_warnings(tmp_path):
    bin_path = resolve_go_backend_bin()
    shim_path = _resolve_python_shim_bin()
    repo_root = Path(__file__).resolve().parents[2]
    port = _free_port()
    data_dir = tmp_path / "data"
    images_dir = tmp_path / "images"
    env = os.environ.copy()
    env.update(
        {
            "PROJECT_ROOT": str(repo_root),
            "GRANIAN_HOST": "127.0.0.1",
            "GRANIAN_PORT": str(port),
            "GRANIAN_WORKERS": "3",
            "GRANIAN_LOOP": "uvloop",
            "DATA_DIR": str(data_dir),
            "DATABASE_FILE": str(data_dir / "app.sqlite3"),
            "IMAGES_DIR": str(images_dir),
            "THUMBNAILS_DIR": str(images_dir / "thumbs"),
            "MASKS_DIR": str(images_dir / "masks"),
            "ALLOW_UNAUTHENTICATED": "true",
        }
    )

    proc = subprocess.Popen(
        [str(bin_path), "serve"],
        cwd=str(repo_root),
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    try:
        base_url = f"http://127.0.0.1:{port}"
        deadline = time.monotonic() + 15.0
        with httpx.Client(base_url=base_url, timeout=3.0) as hc:
            while time.monotonic() < deadline:
                if proc.poll() is not None:
                    raise RuntimeError(proc.stderr.read().decode("utf-8", errors="replace"))
                try:
                    if hc.get("/health").status_code == 200:
                        break
                except httpx.HTTPError:
                    pass
                time.sleep(0.05)
            else:
                raise TimeoutError("Go server did not start")

            # Native healthcheck subcommand
            hc_res = subprocess.run([str(bin_path), "healthcheck"], env=env, capture_output=True, text=True)
            assert hc_res.returncode == 0, hc_res.stderr

            # Legacy python healthcheck shim succeeds and emits deprecation warning
            shim_ok = subprocess.run(
                [
                    str(shim_path),
                    "-c",
                    f"import urllib.request; urllib.request.urlopen('http://localhost:{port}/health')",
                ],
                env=env,
                capture_output=True,
                text=True,
            )
            assert shim_ok.returncode == 0, shim_ok.stderr
            assert "DEPRECATION:" in shim_ok.stderr

            # Arbitrary python invocations fail cleanly with exit 2
            shim_bad = subprocess.run([str(shim_path), "-c", "print(1)"], env=env, capture_output=True, text=True)
            assert shim_bad.returncode == 2
    finally:
        proc.terminate()
        stdout_bytes, stderr_bytes = proc.communicate(timeout=5.0)

    log_text = (stdout_bytes + stderr_bytes).decode("utf-8", errors="replace")
    assert "GRANIAN_WORKERS>1" in log_text
    assert "GRANIAN_LOOP" in log_text


def test_standalone_go_crud_lifecycle(client):
    # Prompt snippet CRUD
    snip = client.post("/api/prompt-snippets", json={"title": "v3", "prompt": "standalone", "favorite": True})
    assert snip.status_code == 200, snip.text
    snips = client.get("/api/prompt-snippets").json()["snippets"]
    assert any(s["title"] == "v3" for s in snips)

    # Overall config & settings
    ov = client.put("/api/settings/overall-config", json={"updates": [{"name": "ENABLE_METRICS", "value": "true"}]})
    assert ov.status_code == 200, ov.text
    assert any(i["name"] == "ENABLE_METRICS" and i["value"] is True for i in ov.json()["items"])

    settings = client.get("/api/settings").json()
    saved = client.post(
        "/api/settings",
        json={
            "active_preset_id": settings["active_preset_id"],
            "preset_name": "StandaloneV3",
            "api_url": "https://api.example.com",
            "api_key": None,
            "api_path": settings["api_path"],
            "default_model": settings["default_model"],
        },
    )
    assert saved.status_code == 200, saved.text
    assert saved.json()["presets"][0]["name"] == "StandaloneV3"

    # Agent conversation create & list
    conv = client.post("/api/agent/conversations", json={"title": "V3 Agent"})
    assert conv.status_code == 201, conv.text
    convs = client.get("/api/agent/conversations").json()
    items = convs.get("items") if isinstance(convs, dict) else convs
    assert any(c["title"] == "V3 Agent" for c in items)


def test_sigterm_closes_active_sse_and_releases_worker_slots(tmp_path):
    from backend.tests.support.contract import _go_test_client

    with _go_test_client(tmp_path, with_process=True) as (client, process):
        with client.stream("GET", "/api/generate/jobs/events") as stream:
            assert stream.status_code == 200
            lines = stream.iter_lines()
            assert next(lines) == "event: jobs"
            assert not stream.is_closed
            process.terminate()
            assert process.wait(timeout=4) == 0

    with sqlite3.connect(tmp_path / "data" / "app.sqlite3") as database:
        assert database.execute("SELECT COUNT(*) FROM worker_heartbeats").fetchone() == (0,)
        assert database.execute("SELECT COUNT(*) FROM sse_slots").fetchone() == (0,)


def test_svg_renderer_cli(tmp_path):
    result = subprocess.run(
        [str(resolve_go_backend_bin()), "svg-render", "32", "24"],
        input=b'<svg xmlns="http://www.w3.org/2000/svg" width="32" height="24">'
              b'<rect width="32" height="24" fill="blue"/><text x="2" y="18">a</text></svg>',
        env=dict(os.environ, DATA_DIR=str(tmp_path)),
        capture_output=True, timeout=15,
    )
    assert result.returncode == 0, result.stderr.decode()
    assert result.stdout.startswith(b"RIFF")
    assert result.stdout[8:12] == b"WEBP"

"""Replay HTTP decisions that must match the frozen v2.0.1 backend."""

from __future__ import annotations

import json
import os
from pathlib import Path
import subprocess
import sys

import pytest


CASES = [
    ("POST", "/api/gallery", "{}", "application/json", 405, "Method Not Allowed", "DELETE"),
    ("PUT", "/api/version", "{}", "application/json", 405, "Method Not Allowed", "GET"),
    ("GET", "/api/unknown-migration-route", None, None, 404, "Not found", None),
    ("POST", "/api/gallery/search", '{"page":null}', "application/json", 422,
     "page - Input should be a valid integer", None),
    ("POST", "/api/gallery/search", '{"page":true}', "application/json", 200, None, None),
    ("POST", "/api/gallery/search", '{"page":"2.0"}', "application/json", 200, None, None),
    ("POST", "/api/gallery/search", '{"include_counts":1.0}', "application/json", 200, None, None),
    ("POST", "/api/gallery/search", '{"page":', "application/json", 422, "8 - JSON decode error", None),
    ("POST", "/api/gallery/search", "{}", "text/plain", 422,
     "Input should be a valid dictionary or object to extract fields from", None),
    ("POST", "/api/prompt-snippets", '{"title":"audit","prompt":"simple","z":1,"a":2}', "application/json",
     422, "z - Extra inputs are not permitted; a - Extra inputs are not permitted", None),
]


def probe(client, cases, origin):
    out = []
    for method, path, payload, content_type, *_ in cases:
        headers = {"Origin": origin}
        if content_type:
            headers["Content-Type"] = content_type
        response = client.request(method, path, content=payload, headers=headers, follow_redirects=False)
        body = response.json()
        out.append([response.status_code, body.get("detail"), response.headers.get("Allow")])
    return out


def test_http_contract_replay(client, tmp_path):
    expected = [list(case[4:]) for case in CASES]
    go_results = probe(client, CASES, str(client.base_url).rstrip("/"))
    for case, got, want in zip(CASES, go_results, expected, strict=True):
        assert got == want, (case[:3], got, want)

    baseline = os.getenv("GO_MIGRATION_BASELINE_DIR")
    if baseline:
        env = dict(os.environ, DATA_DIR=str(tmp_path / "baseline-data"),
                   IMAGES_DIR=str(tmp_path / "baseline-images"), ALLOW_UNAUTHENTICATED="true",
                   ACCESS_KEY="", ENABLE_VERSION_CHECK="false", PYTHONPATH=str(Path(baseline).resolve()))
        result = subprocess.run(
            [sys.executable, str(Path(__file__).resolve())],
            cwd=baseline, env=env, capture_output=True, text=True, timeout=30,
        )
        assert result.returncode == 0, result.stderr
        assert json.loads(result.stdout) == go_results


@pytest.mark.parametrize(("path", "title"), [
    ("/docs", "GPT Image Panel - Swagger UI"),
    ("/docs/oauth2-redirect", "Swagger UI: OAuth2 Redirect"),
    ("/redoc", "GPT Image Panel - ReDoc"),
])
def test_documentation_pages(client, path, title):
    response = client.get(path)
    assert response.status_code == 200
    assert response.headers["Content-Type"].startswith("text/html")
    assert f"<title>{title}</title>" in response.text
    assert "'nonce-" in response.headers["Content-Security-Policy"]
    assert not client.head(path).content


def test_openapi_matches_pinned_contract(client):
    frozen_path = Path(__file__).resolve().parents[2] / "contracts" / "openapi.json"
    response = client.get("/openapi.json")
    assert response.status_code == 200
    assert response.headers["Content-Type"].startswith("application/json")
    assert response.json() == json.loads(frozen_path.read_text())


if __name__ == "__main__":
    from fastapi.testclient import TestClient

    from backend.app.main import app

    with TestClient(app, base_url="http://testserver") as baseline_client:
        print(json.dumps(probe(baseline_client, CASES, "http://testserver")))

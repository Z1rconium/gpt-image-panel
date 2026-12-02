"""Job diagnostics endpoint contract tests.

The endpoint returns only the redacted phase summary and boolean URL markers;
raw follow-up URLs, credentials and query strings must never leave the API.
"""

import json
import sqlite3
import uuid

from backend.tests.support.contract import *  # noqa: F403


def test_job_diagnostics_endpoint_returns_redacted_unit_payload(client):
    job_id = f"diag-{uuid.uuid4().hex}"
    unit_id = f"unit-{uuid.uuid4().hex}"
    now = "2026-01-01T00:00:00+00:00"
    payload = {
        "code": "task_id_missing",
        "stages": [
            {
                "phase": "submit",
                "http": {"method": "POST", "url": "https://api.example.com/submit"},
                "snapshot": {"authorization": "[REDACTED]"},
            }
        ],
    }
    remote = {
        "phase": "submitted",
        "task_id": "job-9",
        "status_url": "https://api.example.com/jobs/9?token=secret",
        "deadline_at": "2026-01-01T00:10:00+00:00",
    }
    conn = sqlite3.connect(str(client.database_file), timeout=10.0)
    try:
        conn.execute("PRAGMA foreign_keys = ON")
        conn.execute("BEGIN IMMEDIATE")
        conn.execute(
            """
            INSERT INTO generate_jobs (
                job_id, status, operation, prompt, size, created_at, updated_at,
                api_preset_id, api_preset_name, api_path
            ) VALUES (?, 'queued', 'generation', 'diag', '1024x1024', ?, ?, 'default', 'Default', '/v1/images/generations')
            """,
            (job_id, now, now),
        )
        conn.execute(
            """
            INSERT INTO image_job_units (
                unit_id, parent_job_id, operation, unit_index, status,
                created_at, updated_at, request_json, api_preset_id, api_preset_name, api_path,
                diagnostics_json, remote_json
            ) VALUES (?, ?, 'generation', 0, 'queued', ?, ?, '{}', 'default', 'Default', '/v1/images/generations', ?, ?)
            """,
            (unit_id, job_id, now, now, json.dumps(payload), json.dumps(remote)),
        )
        conn.commit()
    finally:
        conn.close()

    response = client.get(f"/api/generate/{job_id}/diagnostics")
    assert response.status_code == 200, response.text
    body = response.json()
    assert body["job_id"] == job_id
    assert len(body["units"]) == 1
    unit = body["units"][0]
    assert unit["diagnostics"]["code"] == "task_id_missing"
    assert unit["remote"]["phase"] == "submitted"
    assert unit["remote"]["has_status_url"] is True
    assert unit["remote"]["has_cancel_url"] is False
    # The poll count is only recorded per diagnostics event; a checkpoint-level
    # counter was never updated, so the summary must not advertise one.
    assert "poll_count" not in unit["remote"]
    assert "token=secret" not in json.dumps(body)

    assert client.get("/api/generate/nope/diagnostics").status_code == 404

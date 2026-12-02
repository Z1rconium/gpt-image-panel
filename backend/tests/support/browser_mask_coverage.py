"""Probe the real Go edit admission and gallery coverage for a Playwright export.

Reads JSON with base64 ``image`` and ``mask`` from stdin; writes one JSON line
with the coverage persisted by the Go backend. No external network is contacted.
"""

from __future__ import annotations

import base64
import json
from pathlib import Path
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parents[3]))

from backend.tests.support.contract import _go_test_client, _wait_for_job
from backend.tests.support.fake_upstream import FakeUpstreamServer, ScriptedResponse


def main() -> None:
    payload = json.load(sys.stdin)
    image = base64.b64decode(payload["image"], validate=True)
    mask = base64.b64decode(payload["mask"], validate=True)

    with FakeUpstreamServer() as upstream:
        upstream.enqueue_response(
            "POST",
            "/v1/images/edits",
            ScriptedResponse(
                status=200,
                json_body={"data": [{"b64_json": base64.b64encode(image).decode("ascii")}]},
            ),
        )
        with tempfile.TemporaryDirectory() as directory:
            with _go_test_client(Path(directory), upstream_base_url=upstream.base_url) as client:
                response = client.post(
                    "/api/edits",
                    data={"prompt": "browser coverage probe", "model": "gpt-image-2"},
                    files={
                        "image": ("source.png", image, "image/png"),
                        "mask": ("mask.png", mask, "image/png"),
                    },
                )
                if response.status_code != 202:
                    raise RuntimeError(f"edit admission failed: {response.status_code} {response.text}")
                job = _wait_for_job(client, response.json()["job_id"])
                if job["status"] != "success":
                    raise RuntimeError(f"edit job failed: {job}")
                entry_resp = client.get(f"/api/gallery/{job['image_id']}")
                if entry_resp.status_code != 200:
                    raise RuntimeError(f"gallery fetch failed: {entry_resp.status_code} {entry_resp.text}")
                coverage = entry_resp.json()["mask_coverage"]
                print(json.dumps({"mask_coverage": coverage}))


if __name__ == "__main__":
    main()

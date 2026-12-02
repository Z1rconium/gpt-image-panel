from __future__ import annotations

import httpx

from backend.tests.support.contract import _wait_for_job
from backend.tests.support.fake_upstream import (
    PNG_1X1_BYTES,
    ScriptedResponse,
)


def test_fake_upstream_covers_all_protocols(fake_upstream):
    base = fake_upstream.base_url
    with httpx.Client(base_url=base, timeout=5.0) as http:
        # 1. /v1/images/generations JSON (b64_json + url)
        r = http.post("/v1/images/generations", json={"prompt": "cat", "n": 2, "response_format": "url"})
        assert r.status_code == 200
        data = r.json()
        assert len(data["data"]) == 2
        assert data["data"][0]["url"].startswith(base + "/files/")

        # /files/* PNG bytes
        img = http.get("/files/gen-0.png")
        assert img.status_code == 200
        assert img.content == PNG_1X1_BYTES

        # 2. /v1/images/generations SSE stream
        sse = http.post("/v1/images/generations", json={"prompt": "cat", "stream": True})
        assert sse.status_code == 200
        assert "image_generation.partial_image" in sse.text
        assert "image_generation.completed" in sse.text

        # 3. /v1/images/edits
        edit = http.post("/v1/images/edits", json={"prompt": "edit cat"})
        assert edit.status_code == 200
        assert len(edit.json()["data"]) == 1

        # 4. /v1/responses JSON & SSE
        resp_json = http.post("/v1/responses", json={"input": "draw a dog"})
        assert resp_json.status_code == 200
        assert resp_json.json()["status"] == "completed"

        resp_sse = http.post("/v1/responses", json={"input": "draw a dog", "stream": True})
        assert resp_sse.status_code == 200
        assert "response.image_generation_call.partial_image" in resp_sse.text
        assert "response.completed" in resp_sse.text

        # 5. /v1/chat/completions JSON & SSE
        chat = http.post("/v1/chat/completions", json={"messages": [{"role": "user", "content": "hi"}]})
        assert chat.status_code == 200
        assert chat.json()["choices"][0]["message"]["content"] == "Fake chat completion"

        chat_sse = http.post("/v1/chat/completions", json={"messages": [{"role": "user", "content": "hi"}], "stream": True})
        assert chat_sse.status_code == 200
        assert "data: [DONE]" in chat_sse.text

        # 6. Async provider lifecycle
        sub = http.post("/async/submit", json={"prompt": "async cat"})
        assert sub.status_code == 202
        task_id = sub.json()["task_id"]
        assert http.get(f"/async/status/{task_id}").json()["status"] == "running"
        st2 = http.get(f"/async/status/{task_id}").json()
        assert st2["status"] == "succeeded"
        res = http.get(f"/async/result/{task_id}").json()
        assert len(res["images"]) == 1
        assert http.post(f"/async/cancel/{task_id}").json()["status"] == "cancelled"

        # 7. Scripted fault queue + request recording
        fake_upstream.enqueue_response(
            "POST",
            "/v1/images/generations",
            ScriptedResponse(status=429, json_body={"error": {"message": "rate limited"}}),
        )
        err = http.post("/v1/images/generations", json={"prompt": "boom"})
        assert err.status_code == 429
        assert err.json()["error"]["message"] == "rate limited"

    assert len(fake_upstream.recorded_requests) >= 11
    fake_upstream.reset()
    assert fake_upstream.recorded_requests == []


def test_generate_job_end_to_end_via_fake_upstream(client, live_upstream):
    created = client.post("/api/generate", json={"prompt": "fake upstream e2e", "size": "1024x1024"})
    assert created.status_code == 202
    job_id = created.json()["job_id"]
    finished = _wait_for_job(client, job_id)
    assert finished["status"] == "success"
    assert len(finished["images"]) == 1

    recorded_gen = [req for req in live_upstream.recorded_requests if req.path == "/v1/images/generations"]
    assert len(recorded_gen) == 1
    assert recorded_gen[0].json_body["prompt"] == "fake upstream e2e"

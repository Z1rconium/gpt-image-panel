import copy

from backend.tests.support.contract import *  # noqa: F403

QUEUE_CONFIG = {
    "version": 1,
    "auth": {"header": "Authorization", "scheme": "Key"},
    "submit": {
        "path": "/{{model}}",
        "body": {
            "prompt": "{{prompt}}",
            "image_size": {"width": "{{width}}", "height": "{{height}}"},
            "num_images": "{{n}}",
        },
    },
    "poll": {
        "url_path": "$.status_url",
        "status_path": "$.status",
        "done": ["COMPLETED"],
        "failed": ["FAILED"],
        "interval_seconds": 1,
        "timeout_seconds": 60,
    },
    "result": {"url_path": "$.response_url", "images_path": "$.images[*].url"},
    "cancel": {"url_path": "$.cancel_url", "method": "PUT"},
}


def _config(**overrides):
    data = copy.deepcopy(QUEUE_CONFIG)
    data.update(overrides)
    return data


def _settings_body(settings, **extra):
    return {
        "active_preset_id": settings["active_preset_id"],
        "preset_name": "Queue",
        "api_url": "https://queue.example.com",
        "api_path": "/v1/images/generations",
        **extra,
    }


def test_async_preset_round_trip_and_invariants(client):
    settings = client.get("/api/settings").json()
    assert settings["provider_kind"] == "openai"
    assert settings["presets"][0]["provider_kind"] == "openai"
    assert settings["presets"][0]["provider_config"] is None

    missing = client.post("/api/settings", json=_settings_body(settings, provider_kind="async_json"))
    assert missing.status_code == 422
    assert client.get("/api/settings").json()["provider_kind"] == "openai"

    saved = client.post(
        "/api/settings",
        json=_settings_body(
            settings,
            provider_kind="async_json",
            provider_config=QUEUE_CONFIG,
            supports_mask=True,
        ),
    )
    assert saved.status_code == 200, saved.text
    body = saved.json()
    assert body["provider_kind"] == "async_json"
    assert body["supports_mask"] is False
    preset = body["presets"][0]
    assert preset["provider_kind"] == "async_json"
    assert preset["supports_mask"] is False
    assert preset["provider_config"]["poll"]["done"] == ["COMPLETED"]
    assert preset["provider_config"]["submit"]["path"] == "/{{model}}"

    # Omitted fields keep the stored mapping; the kind can flip back without losing it.
    kept = client.post("/api/settings", json=_settings_body(settings)).json()
    assert kept["presets"][0]["provider_kind"] == "async_json"
    reverted = client.post("/api/settings", json=_settings_body(settings, provider_kind="openai")).json()
    assert reverted["presets"][0]["provider_kind"] == "openai"
    assert reverted["presets"][0]["provider_config"] is not None
    assert reverted["presets"][0]["supports_mask"] is False


def test_invalid_provider_config_is_rejected_with_no_change(client):
    settings = client.get("/api/settings").json()
    bad = copy.deepcopy(QUEUE_CONFIG)
    bad["submit"]["body"]["prompt"] = "{{not_a_variable}}"
    response = client.post(
        "/api/settings",
        json=_settings_body(settings, provider_kind="async_json", provider_config=bad),
    )
    assert response.status_code == 422
    assert client.get("/api/settings").json()["presets"][0]["provider_kind"] == "openai"


def test_created_preset_copies_provider_from_source(client):
    settings = client.get("/api/settings").json()
    client.post(
        "/api/settings",
        json=_settings_body(settings, provider_kind="async_json", provider_config=QUEUE_CONFIG),
    )
    created = client.post(
        "/api/settings/presets",
        json={"name": "Second", "api_url": "https://queue2.example.com"},
    ).json()
    copy_preset = next(p for p in created["presets"] if p["id"] == created["active_preset_id"])
    assert copy_preset["provider_kind"] == "async_json"
    assert copy_preset["provider_config"]["auth"]["scheme"] == "Key"
    assert copy_preset["supports_mask"] is False

    openai = client.post(
        "/api/settings/presets",
        json={"name": "Plain", "provider_kind": "openai", "source_preset_id": created["presets"][0]["id"]},
    ).json()
    plain = next(p for p in openai["presets"] if p["id"] == openai["active_preset_id"])
    assert plain["provider_kind"] == "openai"

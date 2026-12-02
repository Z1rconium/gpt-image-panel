"""Seed a disposable L8 target and exercise its real SSE connections."""

import argparse
import asyncio
from contextlib import AsyncExitStack
from io import BytesIO
import json
import os
import random
import time
import zipfile

import httpx
from PIL import Image


PROMPT = "L8 benchmark fixture"
STREAM = "/api/generate/jobs/events"


def unlock(client, origin):
    if key := os.getenv("ACCESS_KEY"):
        client.post("/api/access", headers={"Origin": origin}, json={"access_key": key}).raise_for_status()


def seed(client, origin):
    def find_sample():
        response = client.post("/api/gallery/search", headers={"Origin": origin},
                               json={"prompt": PROMPT, "page_size": 12})
        for entry in response.raise_for_status().json()["images"]:
            if entry["filename"].startswith("l8-fixture-01"):
                return entry["filename"]
        return None

    if name := find_sample():
        return name

    bundle = BytesIO()
    records = []
    with zipfile.ZipFile(bundle, "w") as archive:
        for i in range(1, 13):
            name = f"l8-fixture-{i:02}.png"
            side = 512 if i == 1 else 64
            pixels = random.Random(i).randbytes(side * side * 3)
            image = Image.frombytes("RGB", (side, side), pixels)
            encoded = BytesIO()
            image.save(encoded, format="PNG")
            archive.writestr(f"images/{name}", encoded.getvalue())
            records.append({"filename": name, "prompt": PROMPT, "size": f"{side}x{side}"})
        archive.writestr("metadata.json", json.dumps({"images": records}))

    response = client.post("/api/import", headers={"Origin": origin},
                           files={"archive": ("l8-fixtures.zip", bundle.getvalue(), "application/zip")})
    job_id = response.raise_for_status().json()["job_id"]
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        job = client.get(f"/api/gallery/import-jobs/{job_id}").raise_for_status().json()
        if job["status"] == "success":
            if name := find_sample():
                return name
            raise RuntimeError("Import succeeded without a downloadable sample")
        if job["status"] in {"failed", "cancelled"}:
            raise RuntimeError(f"Import ended with status {job['status']}")
        time.sleep(0.15)
    raise TimeoutError("Timed out waiting for L8 gallery fixtures")


async def initial_event(response):
    response.raise_for_status()
    if not response.headers.get("Content-Type", "").startswith("text/event-stream"):
        raise RuntimeError("Expected text/event-stream")
    lines = response.aiter_lines()
    async for line in lines:
        if line == "event: jobs":
            return lines
    raise RuntimeError("Stream ended before its initial jobs event")


async def stability(client, connections):
    async def monitor():
        start = time.monotonic()
        async with asyncio.timeout(45), client.stream("GET", STREAM) as response:
            lines = await initial_event(response)
            connected_ms = (time.monotonic() - start) * 1000
            keepalives = 0
            async for line in lines:
                if line == ": keep-alive":
                    keepalives += 1
                    if keepalives == 2:
                        return connected_ms
        raise RuntimeError("Stream ended before two keep-alives")

    samples = await asyncio.gather(*(monitor() for _ in range(connections)))
    print(f"{len(samples)} streams each received two keep-alives. Slowest initial event: {max(samples):.1f} ms.")


async def quota(client, limit):
    async with asyncio.timeout(30):
        async with AsyncExitStack() as opened:
            active = []
            for _ in range(limit):
                response = await opened.enter_async_context(client.stream("GET", STREAM))
                active.append(await initial_event(response))
            async with client.stream("GET", STREAM) as excess:
                if excess.status_code != 429:
                    raise RuntimeError(f"Expected 429 above the per-IP limit, got {excess.status_code}")
        deadline = time.monotonic() + 3
        while time.monotonic() < deadline:
            async with client.stream("GET", STREAM) as replacement:
                if replacement.status_code == 200:
                    await initial_event(replacement)
                    print(f"Rejected connection {limit + 1} and accepted a replacement after release.")
                    return
            await asyncio.sleep(0.1)
    raise RuntimeError("Released slots were not available")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("scenario", choices=("seed", "sse-stability", "sse-quota"))
    parser.add_argument("--base-url", default=os.getenv("BASE_URL", "http://127.0.0.1:9090"))
    parser.add_argument("--connections", type=int)
    args = parser.parse_args()
    if args.connections is not None and args.connections < 1:
        parser.error("--connections must be positive")
    origin = args.base_url.rstrip("/")
    with httpx.Client(base_url=origin, timeout=8, trust_env=False) as client:
        unlock(client, origin)
        if args.scenario == "seed":
            print(seed(client, origin))
            return
        cookies = httpx.Cookies(client.cookies)

    async def exercise():
        async with httpx.AsyncClient(base_url=origin, timeout=httpx.Timeout(20, connect=5),
                                     cookies=cookies, trust_env=False) as client:
            if args.scenario == "sse-stability":
                await stability(client, args.connections or 8)
            else:
                await quota(client, args.connections or 10)

    asyncio.run(exercise())


if __name__ == "__main__":
    main()

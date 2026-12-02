"""Measure v2.0.1 with the PNG corpus produced by the Go L8 benchmark."""

import argparse
from pathlib import Path
import statistics
import sys
import tempfile
import time

from PIL import Image


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("baseline", type=Path, help="v2.0.1 source tree")
    parser.add_argument("corpus", type=Path, help="PNG files written with L8_CORPUS_OUT")
    args = parser.parse_args()
    sys.path.insert(0, str(args.baseline.resolve()))

    from backend.app.core import settings
    from backend.app.repositories.thumbnails import _render_thumbnail
    from backend.app.services.edit_paste_back import paste_back_image

    settings.THUMBNAIL_MAX_SIDE = 512
    result = (args.corpus / "result.png").read_bytes()
    source = args.corpus / "thumbnail.png"
    with tempfile.TemporaryDirectory(prefix="l8-python-") as temp:
        output = Path(temp) / "thumb.webp"
        started = time.perf_counter()
        for _ in range(12):
            if not _render_thumbnail(lambda: Image.open(source), source.name, output):
                raise RuntimeError("Baseline thumbnail generation failed")
        print(f"PYTHON_THUMB_2K_SINGLE img_s={12 / (time.perf_counter() - started):.2f}")

        samples = []
        for _ in range(8):
            started = time.perf_counter()
            outcome = paste_back_image(result, args.corpus / "primary.png", args.corpus / "mask.png")
            samples.append((time.perf_counter() - started) * 1000)
            if outcome.status != "applied":
                raise RuntimeError(f"Baseline paste-back did not apply: {outcome.status}")
        samples.sort()
        median = samples[(len(samples) - 1) // 2]
        p95 = samples[int((len(samples) - 1) * 0.95)]
        print(f"PYTHON_PASTEBACK_2K p50={median:.2f}ms p95={p95:.2f}ms "
              f"mean={statistics.mean(samples):.2f}ms")


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""TenderRadar text-extraction sidecar.

The Go worker owns the pipeline; this process owns only the two things Python
is better at here: reading a PDF text layer, and running an OCR engine when
there isn't one.

Contract (POST /extract, body = raw PDF bytes):

    {"text": "...", "pages": 1, "engine": "pdf-text|tesseract|none",
     "chars": 123, "needs_raster": false, "reason": "..."}

Rules that matter more than throughput:

* Never invent text. If no engine can read the page, say so
  (`needs_raster: true`, `engine: "none"`) and return an empty string.
* Never block forever on a hostile file: hard timeouts on every subprocess.
* Never persist uploads. Everything happens in memory or a temp dir that is
  removed immediately, because the bytes come from the public internet.

Both engines are optional. A deployment with neither still starts and answers
honestly — which is how this sandbox runs, having no root and therefore no
tesseract.
"""

from __future__ import annotations

import io
import json
import logging
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

logging.basicConfig(
    level=os.environ.get("LOG_LEVEL", "INFO"),
    format="%(asctime)s level=%(levelname)s msg=%(message)s",
    stream=sys.stderr,
)
log = logging.getLogger("ocr")

MAX_BYTES = int(os.environ.get("OCR_MAX_BYTES", str(25 << 20)))
MIN_TEXT_LAYER_CHARS = int(os.environ.get("OCR_MIN_TEXT_CHARS", "80"))
OCR_TIMEOUT = float(os.environ.get("OCR_TIMEOUT_SECONDS", "60"))
OCR_LANGS = os.environ.get("OCR_LANGS", "eng")
PORT = int(os.environ.get("PORT", "8090"))

def _has(module: str) -> bool:
    try:
        __import__(module)
        return True
    except Exception:
        return False


PDFTOTEXT = shutil.which("pdftotext")
TESSERACT = shutil.which("tesseract")
PDFTOPPM = shutil.which("pdftoppm")


# --------------------------------------------------------------------------
# Engines
# --------------------------------------------------------------------------
def text_layer(pdf: bytes) -> tuple[str, int]:
    """Read the embedded text layer, if any. Returns (text, pages).

    pdfplumber is the engine of record (spec §5.3: its layout-aware extraction
    keeps table cells in reading order, which matters when the deadline sits in
    a table). pypdf and pdftotext are fallbacks so the sidecar still works in a
    stripped image.
    """
    try:
        import pdfplumber  # type: ignore
    except Exception:  # pragma: no cover - optional dependency
        pdfplumber = None

    if pdfplumber is not None:
        try:
            with pdfplumber.open(io.BytesIO(pdf)) as doc:
                parts = []
                for page in doc.pages:
                    try:
                        parts.append(page.extract_text() or "")
                    except Exception as exc:  # one broken page must not lose the file
                        log.warning("page extract failed: %s", exc)
                return "\n".join(parts), len(doc.pages)
        except Exception as exc:
            log.warning("pdfplumber failed, falling back: %s", exc)

    try:
        from pypdf import PdfReader  # type: ignore
    except Exception:
        if PDFTOTEXT is None:
            return "", 0
        with tempfile.NamedTemporaryFile(suffix=".pdf") as fh:
            fh.write(pdf)
            fh.flush()
            out = subprocess.run(
                [PDFTOTEXT, "-layout", fh.name, "-"],
                capture_output=True, timeout=OCR_TIMEOUT, check=False,
            )
        return out.stdout.decode("utf-8", "replace"), 0

    try:
        reader = PdfReader(io.BytesIO(pdf))
        parts = []
        for page in reader.pages:
            try:
                parts.append(page.extract_text() or "")
            except Exception as exc:
                log.warning("page extract failed: %s", exc)
        return "\n".join(parts), len(reader.pages)
    except Exception as exc:
        log.warning("pdf text layer failed: %s", exc)
        return "", 0


def ocr_pages(pdf: bytes) -> str:
    """Rasterise with pdftoppm and OCR with tesseract. Empty if unavailable."""
    if PDFTOPPM is None or TESSERACT is None:
        return ""
    with tempfile.TemporaryDirectory() as tmp:
        src = os.path.join(tmp, "in.pdf")
        with open(src, "wb") as fh:
            fh.write(pdf)
        prefix = os.path.join(tmp, "page")
        try:
            subprocess.run(
                [PDFTOPPM, "-r", "300", "-gray", "-png", src, prefix],
                capture_output=True, timeout=OCR_TIMEOUT, check=False,
            )
        except subprocess.TimeoutExpired:
            log.warning("pdftoppm timed out")
            return ""

        pages = sorted(p for p in os.listdir(tmp)
                       if p.startswith("page") and p.endswith(".png"))
        chunks = []
        for page in pages:
            try:
                out = subprocess.run(
                    [TESSERACT, os.path.join(tmp, page), "stdout",
                     "-l", OCR_LANGS, "--psm", "6"],
                    capture_output=True, timeout=OCR_TIMEOUT, check=False,
                )
                chunks.append(out.stdout.decode("utf-8", "replace"))
            except subprocess.TimeoutExpired:
                log.warning("tesseract timed out on %s", page)
        return "\n\n".join(c for c in chunks if c.strip())


def clean(text: str) -> str:
    text = text.replace("\r\n", "\n").replace("\r", "\n")
    text = re.sub(r"[ \t\u00a0]+", " ", text)
    text = re.sub(r"\n{3,}", "\n\n", text)
    return text.strip()


def extract(pdf: bytes) -> dict:
    if not pdf.startswith(b"%PDF"):
        return {"text": "", "pages": 0, "engine": "none", "chars": 0,
                "needs_raster": False, "reason": "not a PDF"}

    text, pages = text_layer(pdf)
    text = clean(text)
    if len(text) >= MIN_TEXT_LAYER_CHARS:
        return {"text": text, "pages": pages, "engine": "pdf-text",
                "chars": len(text), "needs_raster": False}

    # No usable text layer: this is a scan. Try a real OCR engine.
    if TESSERACT and PDFTOPPM:
        ocr_text = clean(ocr_pages(pdf))
        if ocr_text:
            return {"text": ocr_text, "pages": pages or 1, "engine": "tesseract",
                    "chars": len(ocr_text), "needs_raster": False}
        return {"text": "", "pages": pages or 1, "engine": "tesseract", "chars": 0,
                "needs_raster": True, "reason": "engine produced no text"}

    return {
        "text": "", "pages": pages or 1, "engine": "none", "chars": 0,
        "needs_raster": True,
        "reason": "image-only PDF and no OCR engine installed (need tesseract + poppler)",
    }


# --------------------------------------------------------------------------
# HTTP
# --------------------------------------------------------------------------
class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):  # keep stderr readable
        log.info("%s - %s", self.address_string(), fmt % args)

    def _send(self, code: int, payload: dict) -> None:
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path in ("/healthz", "/health"):
            try:
                import pdfplumber  # noqa: F401
                text_engine = "pdfplumber"
            except Exception:
                text_engine = "pypdf" if _has("pypdf") else ("pdftotext" if PDFTOTEXT else "none")
            self._send(200, {
                "status": "ok" if (TESSERACT and PDFTOPPM) else "degraded",
                "text_engine": text_engine,
                "tesseract": bool(TESSERACT), "pdftoppm": bool(PDFTOPPM),
                "pdftotext": bool(PDFTOTEXT), "languages": OCR_LANGS,
            })
            return
        self._send(404, {"reason": "not found"})

    def do_POST(self):
        if self.path != "/extract":
            self._send(404, {"reason": "not found"})
            return
        started = time.monotonic()
        try:
            length = int(self.headers.get("Content-Length") or 0)
        except ValueError:
            self._send(400, {"reason": "bad content-length"})
            return
        if length <= 0:
            self._send(400, {"reason": "empty body"})
            return
        if length > MAX_BYTES:
            self._send(413, {"reason": "document too large"})
            return

        pdf = self.rfile.read(length)
        try:
            result = extract(pdf)
        except Exception as exc:  # never leak a stack trace to the caller
            log.exception("extract failed")
            self._send(500, {"reason": f"extraction failed: {type(exc).__name__}"})
            return

        result["duration_ms"] = int((time.monotonic() - started) * 1000)
        log.info("extract bytes=%d engine=%s chars=%d pages=%s",
                 len(pdf), result["engine"], result["chars"], result["pages"])
        self._send(200, result)


def main() -> None:
    log.info("ocr sidecar starting port=%d tesseract=%s pdftoppm=%s pdftotext=%s",
             PORT, TESSERACT, PDFTOPPM, PDFTOTEXT)
    if not (TESSERACT and PDFTOPPM):
        log.warning("no OCR engine available: scanned PDFs will report "
                    "needs_raster=true and their deadlines stay unknown")
    srv = ThreadingHTTPServer(("0.0.0.0", PORT), Handler)
    srv.daemon_threads = True
    srv.serve_forever()


if __name__ == "__main__":
    main()

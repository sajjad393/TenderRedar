#!/usr/bin/env python3
"""Generate the PDF fixtures the document tests run against.

Two fixtures, deliberately different in the way that matters:

  notice_textlayer.pdf  — a notice laid out like a CDA advertisement but *born*
                          digital, so it has a real text layer. This is the
                          happy path: pdf-text extraction, deadline recovered.
  notice_scanned.pdf    — the same notice rendered to an image and wrapped in a
                          one-page PDF with no text layer, i.e. an exact
                          structural stand-in for the real CDA scans. This one
                          drives the "needs raster / stay unknown" path.

Run:  python3 make_fixtures.py        (writes into ./testdata)

Requires reportlab, pypdf and Pillow — development-only dependencies. The committed
fixtures mean the tests themselves need neither.
"""

from __future__ import annotations

import io
import os
import sys

from reportlab.lib.pagesizes import A4
from reportlab.lib.units import mm
from reportlab.lib.utils import ImageReader
from reportlab.pdfgen import canvas

OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "testdata")

HEADER = [
    "CAPITAL DEVELOPMENT AUTHORITY",
    "SECTION OFFICER (PROCUREMENT)",
    "NOTICE INVITING TENDER",
]
BODY = [
    "Name of Work: Construction of overhead water tank at Sector G-11, Islamabad",
    "Tender No.: CDA/PROC/2026/4471",
    "Estimated Cost: Rs. 41,500,000",
    "Bid Security: Rs. 830,000 (two percent)",
    "Date of Issue: 12/12/2026",
    "Last date for submission of bids: 18/12/2026 at 1130 hours",
    "Bids will be opened on the same day in the Committee Room.",
    "This notice is also available on the CDA website.",
]


def write_textlayer(path: str) -> None:
    c = canvas.Canvas(path, pagesize=A4)
    width, height = A4
    y = height - 30 * mm
    c.setFont("Helvetica-Bold", 14)
    for line in HEADER:
        c.drawString(25 * mm, y, line)
        y -= 8 * mm
    y -= 4 * mm
    c.setFont("Helvetica", 10.5)
    for line in BODY:
        c.drawString(25 * mm, y, line)
        y -= 6 * mm
    c.showPage()
    c.save()


def write_scanned(path: str) -> None:
    """Render HEADER+BODY to a grayscale bitmap and embed it with no text layer.

    Pillow draws the pixels (no OCR engine and no fancy reportlab backend is
    needed to *build* the fixture) and pypdf embeds the result as a page image,
    which is precisely how a scanned notice is structured — so pypdf extracts
    zero characters from it, exactly like the real CDA files.
    """
    from PIL import Image, ImageDraw, ImageFont
    from pypdf import PdfReader, PdfWriter

    scale = 150 / 72.0  # 150 dpi over a 72 dpi page
    width, height = int(595 * scale), int(842 * scale)
    img = Image.new("L", (width, height), color=245)
    draw = ImageDraw.Draw(img)

    def font(size: float, bold: bool = False):
        name = "DejaVuSans-Bold.ttf" if bold else "DejaVuSans.ttf"
        for base in ("/usr/share/fonts/truetype/dejavu", "/usr/share/fonts"):
            candidate = os.path.join(base, name)
            if os.path.exists(candidate):
                return ImageFont.truetype(candidate, int(size * scale))
        return ImageFont.load_default()

    y = int(30 * scale)
    for line in HEADER:
        draw.text((int(25 * scale), y), line, fill=20, font=font(14, bold=True))
        y += int(9 * scale)
    y += int(6 * scale)
    for line in BODY:
        draw.text((int(25 * scale), y), line, fill=30, font=font(10.5))
        y += int(7 * scale)

    png = io.BytesIO()
    img.save(png, format="PNG")
    png.seek(0)

    buf = io.BytesIO()
    c = canvas.Canvas(buf, pagesize=A4)
    c.drawImage(ImageReader(png), 0, 0, width=595, height=842)
    c.showPage()
    c.save()
    buf.seek(0)

    reader = PdfReader(buf)
    writer = PdfWriter()
    for page in reader.pages:
        writer.add_page(page)
    writer.add_metadata({"/Producer": "TenderRadar fixture generator"})
    with open(path, "wb") as fh:
        writer.write(fh)


def assert_no_text_layer(path: str) -> None:
    from pypdf import PdfReader
    text = "".join((p.extract_text() or "") for p in PdfReader(path).pages)
    if text.strip():
        raise SystemExit(f"{path} still has a text layer ({len(text)} chars); "
                         "the pipeline test would not exercise the scan path")


def main() -> None:
    os.makedirs(OUT, exist_ok=True)
    text_path = os.path.join(OUT, "notice_textlayer.pdf")
    scan_path = os.path.join(OUT, "notice_scanned.pdf")
    write_textlayer(text_path)
    write_scanned(scan_path)
    assert_no_text_layer(scan_path)
    for p in (text_path, scan_path):
        print(f"{os.path.basename(p):24s} {os.path.getsize(p):>7d} bytes")


if __name__ == "__main__":
    main()

# Text extraction sidecar (spec §5.3).
#
# Python is used for exactly two jobs: reading a PDF text layer and running an
# OCR engine. The pipeline — fetching, hashing, scanning, storing, extracting
# deadlines — stays in Go.
#
# The OCR binaries are system packages, not pip packages:
#     tesseract-ocr tesseract-ocr-urd poppler-utils
# The image below installs them. If they are missing, the service still starts
# and answers "needs_raster: true" instead of inventing text.

FROM python:3.12-slim

ENV PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1 \
    PIP_NO_CACHE_DIR=1 \
    PORT=8090

# tesseract for reading scans, poppler-utils for rasterising PDFs.
# tesseract-ocr-urd is the Urdu model: several notices are Urdu-only.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
        tesseract-ocr \
        tesseract-ocr-urd \
        poppler-utils \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

COPY worker.py .

# Run as a non-root user: this process parses hostile input.
RUN useradd --system --uid 10001 --create-home ocr && chown -R ocr:ocr /app
USER ocr

EXPOSE 8090

HEALTHCHECK --interval=30s --timeout=5s --retries=3 \
    CMD python3 -c "import urllib.request,sys; sys.exit(0 if urllib.request.urlopen('http://127.0.0.1:8090/healthz', timeout=3).status==200 else 1)"

CMD ["python3", "worker.py"]

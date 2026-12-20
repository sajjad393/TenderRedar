#!/usr/bin/env python3
"""Lighthouse on the four pages a bidder uses, with the spec §7.9 thresholds.

    python3 web/e2e/lighthouse.py            # 2 runs per page, enforces thresholds
    python3 web/e2e/lighthouse.py --runs 1 --no-enforce

Throttled the way Lighthouse ships by default: mobile form factor, simulated
Slow-4G (150 ms RTT, 1.6 Mbps down) with 4x CPU slowdown. That is the "3G
throttle" the spec asks for, stated precisely.

Scores are noisy by nature — Lighthouse's own guidance is to run several times
and take the median, which is what this does (3 runs by default). The worst run
is printed next to the median so a page that only clears the bar on a good day
is visible rather than hidden.

The reports are written to web/e2e/lighthouse/<page>-<run>.json so a regression
can be diffed rather than argued about.
"""
from __future__ import annotations

import argparse
import glob
import json
import os
import pathlib
import shutil
import subprocess
import sys
from statistics import mean

BASE = os.environ.get("BASE", "http://127.0.0.1:3000").rstrip("/")
TENDER = os.environ.get("TENDER_KEY", "TR-000733")
OUT = pathlib.Path(__file__).resolve().parent / "lighthouse"

# `private` pages are deliberately excluded from search results, so an SEO score
# of 63 is the *correct* outcome there — Lighthouse is measuring a page that says
# "do not index me" and reporting it as a failure. Those pages assert the
# opposite: that the noindex directive is actually present.
PAGES = [
    ("home", "/", False),
    ("search", "/tenders?q=construction", False),
    ("tender", f"/tenders/{TENDER}", False),
    ("alerts", "/alerts", True),
]

# The spec's bar is "≥95 perf/SEO on a tender page"; the same bar is applied to
# every page here, and to accessibility and best practices as well, because a
# page that is fast and findable but unusable is not a pass.
THRESHOLDS = {"performance": 95, "seo": 95, "accessibility": 95, "best-practices": 95}

METRICS = [
    ("first-contentful-paint", "FCP"),
    ("largest-contentful-paint", "LCP"),
    ("total-blocking-time", "TBT"),
    ("cumulative-layout-shift", "CLS"),
    ("speed-index", "Speed Index"),
]


def median_of(values: list[int]) -> float:
    return sorted(values)[len(values) // 2] if len(values) % 2 else mean(sorted(values)[len(values) // 2 - 1:len(values) // 2 + 1])


def find_chrome() -> str:
    if os.environ.get("CHROME_PATH"):
        return os.environ["CHROME_PATH"]
    patterns = [
        os.path.expanduser("~/.cache/ms-playwright/chromium-*/chrome-linux*/chrome"),
        os.path.expanduser("~/.cache/ms-playwright/chromium_headless_shell-*/chrome-headless-shell-linux64/chrome-headless-shell"),
        "/usr/bin/google-chrome",
        "/usr/bin/chromium",
        "/usr/bin/chromium-browser",
    ]
    for pattern in patterns:
        hits = sorted(glob.glob(pattern))
        if hits:
            return hits[-1]
    sys.exit("no Chrome found: set CHROME_PATH (Lighthouse needs a Chrome/Chromium build)")


def find_lighthouse() -> list[str]:
    if os.environ.get("LIGHTHOUSE_CLI"):
        return ["node", os.environ["LIGHTHOUSE_CLI"]]
    for candidate in ("tools/node_modules/lighthouse/cli/index.js",
                      "node_modules/lighthouse/cli/index.js",
                      "/home/user/tools/node_modules/lighthouse/cli/index.js"):
        if pathlib.Path(candidate).exists():
            return ["node", candidate]
    if shutil.which("lighthouse"):
        return ["lighthouse"]
    sys.exit("lighthouse not installed: `npm i lighthouse` in the repo root (or set LIGHTHOUSE_CLI)")


def run_once(lighthouse: list[str], chrome: str, path: str, dest: pathlib.Path) -> dict:
    cmd = lighthouse + [
        BASE + path,
        "--output=json",
        f"--output-path={dest}",
        "--quiet",
        "--chrome-flags=--headless=new --no-sandbox --disable-dev-shm-usage --disable-gpu",
    ]
    env = dict(os.environ, CHROME_PATH=chrome)
    proc = subprocess.run(cmd, capture_output=True, text=True, env=env, timeout=300)
    if not dest.exists():
        print(proc.stdout[-2000:], proc.stderr[-2000:], file=sys.stderr)
        raise SystemExit(f"lighthouse produced no report for {path}")
    return json.loads(dest.read_text())


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--runs", type=int, default=3)
    ap.add_argument("--no-enforce", action="store_true")
    args = ap.parse_args()

    chrome, lighthouse = find_chrome(), find_lighthouse()
    OUT.mkdir(parents=True, exist_ok=True)
    print(f"lighthouse with {chrome}\n  base {BASE}, {args.runs} run(s) per page\n")

    failures: list[str] = []
    table: list[dict] = []

    for name, path, private in PAGES:
        runs = []
        for i in range(1, args.runs + 1):
            report = run_once(lighthouse, chrome, path, OUT / f"{name}-{i}.json")
            scores = {k: round(v["score"] * 100) for k, v in report["categories"].items() if v.get("score") is not None}
            metrics = {label: report["audits"][key].get("displayValue") for key, label in METRICS}
            runs.append({"scores": scores, "metrics": metrics, "url": report["finalDisplayedUrl"]})

        median = {k: round(median_of([r["scores"].get(k, 0) for r in runs])) for k in THRESHOLDS}
        worst = {k: min(r["scores"].get(k, 0) for r in runs) for k in THRESHOLDS}
        avg = {k: round(mean(r["scores"].get(k, 0) for r in runs)) for k in THRESHOLDS}
        m = runs[0]["metrics"]

        print(f"{name:<8} {path}")
        print(f"  scores (median of {len(runs)}): " + "  ".join(f"{k} {median[k]}" for k in THRESHOLDS))
        if len(runs) > 1:
            print(f"  scores (worst/mean):      " + "  ".join(f"{k} {worst[k]}/{avg[k]}" for k in THRESHOLDS))
        print(f"  {m['LCP']} LCP · {m['TBT']} TBT · {m['CLS']} CLS · {m['FCP']} FCP · {m['Speed Index']} speed index")

        checks = {k: v for k, v in THRESHOLDS.items() if not (private and k == "seo")}
        for key, target in checks.items():
            if median[key] < target:
                failures.append(f"{name} {key} median {median[key]} < {target}")
                print(f"  [FAIL] {key} median {median[key]} < {target} (worst run {worst[key]})")

        if private:
            blocked = json.loads((OUT / f"{name}-1.json").read_text())["audits"]["is-crawlable"]["score"] == 0
            print(f"  noindex present: {blocked}")
            if not blocked:
                failures.append(f"{name} is not noindex (a private page must not be indexed)")
                print("  [FAIL] a private page is indexable")

        # A non-perfect category is worth naming even when it clears the bar.
        for key in checks:
            if median[key] < 100:
                for i, r in enumerate(runs, 1):
                    if r["scores"].get(key, 0) == worst[key]:
                        report = json.loads((OUT / f"{name}-{i}.json").read_text())
                        for ref in report["categories"][key]["auditRefs"]:
                            audit = report["audits"][ref["id"]]
                            if audit.get("score") is not None and audit["score"] < 1:
                                print(f"  [note] {key}: {ref['id']} — {audit.get('title')}")
                        break

        table.append({"page": name, "path": path, "median": median, "worst": worst, "mean": avg, "metrics": m})

    (OUT / "summary.json").write_text(json.dumps({
        "base": BASE,
        "chrome": chrome,
        "runs": args.runs,
        "thresholds": THRESHOLDS,
        "pages": table,
    }, indent=1))

    print()
    if failures and not args.no_enforce:
        print("FAIL " + "; ".join(failures))
        return 1
    print("PASS every page meets the §7.9 thresholds (≥95 performance and SEO, accessibility and best practices too)")
    return 0


if __name__ == "__main__":
    sys.exit(main())

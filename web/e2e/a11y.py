#!/usr/bin/env python3
"""Accessibility audit with axe-core, driven through Playwright.

Spec §7.9 asks for an a11y pass over the four pages a bidder actually uses:
home, the search list, one tender, and the alert builder. This runs axe-core
with the WCAG 2.0/2.1/2.2 A+AA rule sets on each of them (plus the login page and
the two directory pages, because those are one link away from every screen).

    FROM=https://... BASE=http://127.0.0.1:3000 python3 web/e2e/a11y.py

Exit code is 0 only when nothing at "serious" or "critical" impact is found —
the levels that make a screen unusable with a screen reader or keyboard — and it
prints every violation either way, including the moderate ones it is not failing
on. `--all` fails on any impact, which is how a strict WCAG 2.1 AA claim should
be read.

The axe bundle comes from node (see `make a11y`); nothing is fetched at run time,
so the audit works offline and in CI.
"""
from __future__ import annotations

import argparse
import json
import os
import pathlib
import subprocess
import sys
from typing import Any
from urllib.parse import urlparse

from playwright.sync_api import sync_playwright

BASE = os.environ.get("BASE", "http://127.0.0.1:3000").rstrip("/")
_AXE_CANDIDATES = [
    "tools/node_modules/axe-core/axe.min.js",
    "node_modules/axe-core/axe.min.js",
    "/home/user/tools/node_modules/axe-core/axe.min.js",
]
AXE = pathlib.Path(os.environ.get("AXE_PATH") or next((c for c in _AXE_CANDIDATES if pathlib.Path(c).exists()), _AXE_CANDIDATES[0]))
OUT = pathlib.Path(__file__).resolve().parent / "a11y"
SHOTS = pathlib.Path(__file__).resolve().parent / "screenshots"

# One tender key that exists in the seeded catalogue.
TENDER = os.environ.get("TENDER_KEY", "TR-000733")

PAGES = [
    ("home", "/"),
    ("search", "/tenders?q=construction"),
    ("tender detail", f"/tenders/{TENDER}"),
    ("alerts", "/alerts"),
    ("login", "/login"),
    ("organizations", "/organizations"),
    ("sources", "/sources"),
]

# The extraction workspace (Phase 11) sits behind a session, so it is only
# audited when a token is supplied:
#   A11Y_ACCESS_COOKIE=<tr_user_at value> A11Y_SITE_ID=<uuid> python3 e2e/a11y.py
# Without them the public pages are audited exactly as before.
ACCESS_COOKIE = os.environ.get("A11Y_ACCESS_COOKIE", "")
SITE_ID = os.environ.get("A11Y_SITE_ID", "")
if ACCESS_COOKIE:
    PAGES += [("my data", "/my-data"), ("add a website", "/my-data/new")]
    if SITE_ID:
        PAGES.append(("site workspace", f"/my-data/{SITE_ID}"))

# WCAG 2.0 A/AA, 2.1 A/AA and 2.2 AA. "best-practice" is reported but not failed.
TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"]
FAIL_ON = {"serious", "critical"}


def axe_source() -> str:
    if not AXE.exists():
        sys.exit(f"axe-core not found at {AXE}; run `make a11y` (it installs it) or set AXE_PATH")
    return AXE.read_text()


def run_axe(page, source: str) -> dict[str, Any]:
    page.add_script_tag(content=source)
    return page.evaluate(
        """async (tags) => {
            const results = await axe.run(document, {
                runTags: tags,
                resultTypes: ['violations', 'incomplete'],
                reporter: 'v2',
            });
            return JSON.parse(JSON.stringify(results));
        }""",
        TAGS,
    )


def node_summary(node: dict[str, Any]) -> str:
    target = " ".join(node.get("target", []))
    html = (node.get("html") or "")[:160].replace("\n", " ")
    return f"      {target}\n        {html}"


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--all", action="store_true", help="fail on every impact level, not just serious/critical")
    args = ap.parse_args()

    source = axe_source()
    OUT.mkdir(parents=True, exist_ok=True)
    SHOTS.mkdir(parents=True, exist_ok=True)

    failures: list[str] = []
    summary: list[dict[str, Any]] = []

    with sync_playwright() as p:
        browser = p.chromium.launch()
        # A 1280x800 window keeps contrast checking honest (axe skips off-screen
        # text) while still exercising the responsive layout at its breakpoint.
        page = browser.new_page(viewport={"width": 1280, "height": 800})
        if ACCESS_COOKIE:
            page.context.add_cookies([{
                "name": "tr_user_at",
                "value": ACCESS_COOKIE,
                "domain": urlparse(BASE).hostname or "localhost",
                "path": "/",
            }])
        for name, path in PAGES:
            url = BASE + path
            resp = page.goto(url, wait_until="domcontentloaded", timeout=45_000)
            page.wait_for_timeout(700)  # let client components paint
            title = page.title()
            results = run_axe(page, source)

            slug = path.strip("/").replace("/", "-").replace("?", "_").replace("=", "-") or "home"
            (OUT / f"{slug}.json").write_text(json.dumps(results, indent=1))

            violations = results.get("violations", [])
            page_fails = [v for v in violations if v.get("impact") in FAIL_ON]
            if args.all:
                page_fails = violations
            if page_fails:
                failures.append(name)

            print(f"\n{name:<16} {path}")
            print(f"  HTTP {resp.status if resp else '?'}  ·  <title>{title}</title>")
            if not violations:
                print("  no violations")
            for v in violations:
                mark = "FAIL" if v in page_fails else "note"
                print(f"  [{mark}] {v['id']} ({v['impact']}): {v['help']} — {len(v['nodes'])} node(s)")
                for node in v["nodes"][:4]:
                    print(node_summary(node))
                if len(v["nodes"]) > 4:
                    print(f"      … and {len(v['nodes']) - 4} more")

            summary.append({
                "page": name,
                "path": path,
                "status": resp.status if resp else None,
                "violations": [{"id": v["id"], "impact": v["impact"], "nodes": len(v["nodes"])} for v in violations],
            })

        # Keyboard: the first Tab must reach a visible, named control — the skip
        # link — and pressing Enter on it must actually move focus into the page
        # content rather than back onto the nav.
        page.goto(BASE + "/tenders", wait_until="domcontentloaded")
        page.wait_for_timeout(300)
        page.keyboard.press("Tab")
        first = page.evaluate(
            """() => {
                const el = document.activeElement;
                if (!el) return null;
                const style = getComputedStyle(el);
                return {
                    tag: el.tagName.toLowerCase(),
                    text: (el.innerText || el.value || el.getAttribute('aria-label') || '').trim().slice(0, 60),
                    visible: !!(el.offsetWidth || el.offsetHeight),
                    outline: style.outlineStyle,
                };
            }"""
        )
        print(f"\nkeyboard        first Tab → {first}")
        if not first or not first["visible"]:
            failures.append("keyboard")
            print("  [FAIL] the first Tab stop is not a visible element")
        elif not first["text"]:
            failures.append("keyboard")
            print("  [FAIL] the first Tab stop has no accessible name")

        page.keyboard.press("Enter")
        page.wait_for_timeout(200)
        landed = page.evaluate(
            """() => {
                const el = document.activeElement;
                if (!el) return null;
                const inNav = !!el.closest('nav');
                return {id: el.id, tag: el.tagName.toLowerCase(), inNav};
            }"""
        )
        print(f"keyboard        Enter on the skip link → {landed}")
        if not landed or landed["inNav"] or landed["id"] != "main-content":
            failures.append("skip-link")
            print("  [FAIL] the skip link did not move focus into the page content")

        browser.close()

    (OUT / "summary.json").write_text(json.dumps(
        {"base": BASE, "tags": TAGS, "fail_on": sorted(FAIL_ON) if not args.all else "all", "pages": summary}, indent=1))

    total = sum(len(p["violations"]) for p in summary)
    print(f"\n{len(PAGES)} pages · {total} violation types · output in {OUT.relative_to(pathlib.Path.cwd()) if OUT.is_relative_to(pathlib.Path.cwd()) else OUT}")
    if failures:
        print(f"FAIL {', '.join(failures)}")
        return 1
    print("PASS no serious or critical WCAG 2.1 AA violations" if not args.all else "PASS no violations at any impact level")
    return 0


if __name__ == "__main__":
    sys.exit(main())

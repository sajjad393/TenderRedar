#!/usr/bin/env python3
"""End-to-end smoke test: search → filter → detail → official link.

Spec §10 asks for one smoke test over the path a bidder actually walks. It is a
script rather than a browser unit test on purpose: it drives the real Next.js
server against the real API, because every bug it is meant to catch (a cached
page, a broken API call, a proxy header) lives exactly at that seam.

    python3 e2e/smoke.py                    # against http://localhost:3000
    BASE=http://127.0.0.1:3000 python3 e2e/smoke.py

Exits 0 on success, 1 with a screenshot and a message on the first failure.
"""

from __future__ import annotations

import os
import re
import sys
import time
from urllib.parse import urlparse

from playwright.sync_api import sync_playwright, expect

BASE = os.environ.get("BASE", "http://localhost:3000").rstrip("/")
SHOTS = os.environ.get("SHOTS_DIR", os.path.join(os.path.dirname(__file__), "screenshots"))
# Hosts a "View Official Notice" link is allowed to point at. Anything else means
# the tender detail page is sending readers somewhere we do not trust.
PORTAL_HOSTS = (
    "cda.gov.pk",
    "nust.edu.pk",
    "rda.gop.pk",
    "epads.gov.pk",
    "epms.ppra.gov.pk",
    "eproc.punjab.gov.pk",
    "punjab.eprocure.gov.pk",
    "pims.gov.pk",
    "mci.gov.pk",
)


class Failure(AssertionError):
    pass


def check(condition: bool, message: str) -> None:
    if not condition:
        raise Failure(message)


def goto(page, url: str, selector: str = ".tender-row", timeout: int = 20_000) -> None:
    """Navigate and wait for the rendered result, not for the network to go idle.

    `networkidle` is the wrong signal here: Next keeps streaming and prefetching,
    so the socket goes quiet at times that have nothing to do with whether the
    list has rendered. Waiting for the selector is what the reader sees.
    """
    page.goto(url, wait_until="domcontentloaded")
    page.wait_for_selector(selector, timeout=timeout)


def settle(page, selector: str = ".tender-row", timeout: int = 20_000) -> None:
    page.wait_for_selector(selector, timeout=timeout)


def shot(page, name: str) -> str:
    os.makedirs(SHOTS, exist_ok=True)
    path = os.path.join(SHOTS, f"e2e-{name}.png")
    page.screenshot(path=path, full_page=True)
    return path


def run() -> None:
    with sync_playwright() as p:
        browser = p.chromium.launch()
        page = browser.new_page(viewport={"width": 1280, "height": 900})
        # Anything the browser logs as an error is a failure: a hydration
        # mismatch or a 500 in a fetch is exactly the kind of thing that looks
        # fine in a screenshot and is broken for a reader.
        console_errors: list[str] = []
        page.on("console", lambda m: console_errors.append(m.text) if m.type == "error" else None)
        page.on(
            "pageerror",
            lambda e: console_errors.append(str(e)),
        )

        try:
            # 1. Search -----------------------------------------------------
            goto(page, f"{BASE}/tenders")
            check(page.locator(".tender-row").count() > 0, "the directory listed no tenders at all")

            box = page.get_by_label("Search tenders")
            box.fill("construction")
            # The box debounces into a client-side URL replace; wait for the
            # server-rendered list to come back with the query applied.
            expect(page).to_have_url(re.compile(r"[?&]q=construction"), timeout=10_000)
            settle(page)

            rows = page.locator(".tender-row")
            check(rows.count() > 0, "the search returned nothing for a term that exists in the seed")
            first_href = rows.first.get_attribute("href") or ""
            check("/tenders/" in first_href, f"result row does not link to a tender: {first_href!r}")
            check(
                page.locator(".chips .chip").count() >= 1,
                "the active search is not shown as a removable filter chip",
            )

            # 2. Filter -----------------------------------------------------
            goto(page, f"{BASE}/tenders?hq_city=Islamabad")
            check(page.locator(".tender-row").count() > 0, "the city filter emptied the directory")
            city_chip = page.locator(".chips .chip", has_text="HQ Islamabad")
            check(city_chip.count() == 1, "the city filter is not shown as a chip")

            # Adding a search on top of a filter must keep the filter.
            page.get_by_label("Search tenders").fill("hostel")
            expect(page).to_have_url(re.compile(r"hq_city=Islamabad"), timeout=10_000)
            expect(page).to_have_url(re.compile(r"q=hostel"), timeout=10_000)
            settle(page)
            check(
                page.locator(".chips .chip", has_text="HQ Islamabad").count() == 1,
                "typing in the search box dropped the city filter",
            )

            # Removing the chip must keep the search.
            page.locator(".chips .chip", has_text="HQ Islamabad").click()
            # Link-driven navigation is a client-side route change; wait for the
            # URL itself rather than for the network to go quiet, which it does
            # before React has replaced the page.
            page.wait_for_url(
                lambda url: "hq_city" not in url and "q=hostel" in url, timeout=10_000
            )
            settle(page)

            # 3. Detail -----------------------------------------------------
            goto(page, f"{BASE}/tenders?q=construction")
            page.locator(".tender-row").first.click()
            page.wait_for_selector("h1", timeout=20_000)
            page.wait_for_url(re.compile(r"/tenders/TR-\d{6}"), timeout=20_000)
            check(re.search(r"/tenders/TR-\d{6}", page.url) is not None,
                  f"a result did not open a tender detail page: {page.url}")

            heading = page.locator("h1")
            check(heading.count() == 1 and heading.inner_text().strip() != "", "the detail page has no heading")
            code = re.search(r"TR-\d{6}", page.url).group(0)
            check(code in page.content(), f"the detail page does not show its own public code {code}")

            # The official link is the product. It must exist, point at a
            # portal we trust, open in a new tab, and not leak the referrer.
            official = page.get_by_role("link", name=re.compile("View Official Notice"))
            check(official.count() == 1, "there is no 'View Official Notice' link")
            href = official.get_attribute("href") or ""
            host = urlparse(href).hostname or ""
            check(
                any(host == h or host.endswith("." + h) for h in PORTAL_HOSTS),
                f"the official link points outside the source list: {href!r}",
            )
            check(official.get_attribute("target") == "_blank", "the official link does not open in a new tab")
            rel = official.get_attribute("rel") or ""
            check("noopener" in rel, f"the official link is missing rel=noopener ({rel!r})")

            # Sitemap/canonical sanity: the page advertises itself.
            canonical = page.locator('link[rel="canonical"]')
            check(canonical.count() == 1, "the detail page has no canonical link")

            # 4. Saved notices need a session; the sign-in page must be reachable
            page.goto(f"{BASE}/alerts", wait_until="domcontentloaded")
            page.wait_for_timeout(1500)
            check(
                "/login" in page.url or page.locator("text=Sign in").count() > 0,
                "/alerts neither showed the account page nor sent a visitor to sign in",
            )

            # 5. My extracted data (Phase 11) ---------------------------------
            # The workspace is the one part of the site a bidder reaches through
            # a form rather than a link, so the sign-in form is part of the path:
            # if it breaks, none of the extraction pages can be used at all.
            page.goto(f"{BASE}/my-data", wait_until="domcontentloaded")
            page.wait_for_timeout(1200)
            check(
                "/login" in page.url or page.locator("text=Sign in to collect").count() > 0,
                "/my-data neither showed the workspace nor sent a visitor to sign in",
            )

            email = os.environ.get("SMOKE_EMAIL", "demo@tenderradar.pk")
            password = os.environ.get("SMOKE_PASSWORD", "AdminDemo12345!")
            # goto()/settle() wait for .tender-row, which does not exist on an
            # account page: wait for the form instead.
            page.goto(f"{BASE}/login?next=/my-data", wait_until="domcontentloaded")
            page.wait_for_selector("input[name=email]", timeout=20_000)
            page.fill("input[name=email]", email)
            page.fill("input[name=password]", password)
            with page.expect_navigation(wait_until="domcontentloaded", timeout=30_000):
                page.get_by_role("button", name=re.compile("Sign in", re.I)).first.click()
            page.wait_for_timeout(2000)
            check("/my-data" in page.url, f"signing in did not reach /my-data: {page.url}")
            body = page.inner_text("body")
            check("My extracted data" in body or "extracted data" in body.lower(),
                  "the workspace does not identify itself")
            check(page.locator("text=Add a website").count() > 0,
                  "the workspace has no way to add a website")

            # Export is the deliverable: the three format buttons must exist on a
            # site page, and the record table must render real rows.
            site_link = page.locator("a", has_text=re.compile("^Open$")).first
            if site_link.count() > 0:
                site_link.click()
                page.wait_for_load_state("domcontentloaded")
                page.wait_for_timeout(2000)
                for label in ("Export PDF", "Export CSV", "Export XLSX"):
                    check(page.locator(f"text={label}").count() > 0,
                          f"the site workspace has no {label} control")
                check(page.locator("table.table").count() > 0,
                      "the site workspace shows no records table")

            check(not console_errors, "the browser logged errors: " + " | ".join(console_errors[:3]))
            print("PASS  search → filter → detail → official link → my data")
        except Exception as exc:  # noqa: BLE001 — the report is the point
            path = shot(page, "failure")
            print(f"FAIL  {exc}\n      screenshot: {path}\n      page: {page.url}", file=sys.stderr)
            raise SystemExit(1) from exc
        finally:
            browser.close()


if __name__ == "__main__":
    started = time.time()
    run()
    print(f"      {time.time() - started:.1f}s")

# Accessibility and Lighthouse — spec §7.9

Two independent tools, because they do not agree about what matters: **axe-core**
knows WCAG rules intimately and checks semantics; **Lighthouse** measures what a
throttled phone actually experiences and checks conventions (canonical URLs, touch
target sizes) that axe treats as advisory. Every defect below was found by the tool
named in its row, and one of them was found by Lighthouse only.

Reproduce:

```bash
make a11y-deps     # npm i lighthouse axe-core into tools/ (dev only)
make a11y          # axe-core, 7 pages, WCAG 2.0/2.1/2.2 A+AA
make lighthouse    # 3 runs per page, mobile + simulated Slow 4G
```

## Results

axe-core, WCAG 2.0/2.1/2.2 A+AA, 1280×800:

| Page | Serious/critical violations | Notes |
|---|---|---|
| `/` | 0 | was 1 (`color-contrast`) |
| `/tenders?q=construction` | 0 | was 3 (`color-contrast`, `aria-allowed-role`, `heading-order`) |
| `/tenders/TR-000733` | 0 | was 1 (`link-in-text-block`) |
| `/alerts` | 0 | clean from the start |
| `/login` | 0 | was 2 (`landmark-one-main`, `region`) |
| `/organizations`, `/sources` | 0 | `heading-order` fixed |

Keyboard: the first <kbd>Tab</kbd> reaches **"Skip to main content"**, and
<kbd>Enter</kbd> moves focus to the page's content region, not back to the nav.

Lighthouse, mobile form factor, simulated Slow 4G (150 ms RTT, 1.6 Mbps, 4× CPU
slowdown) — median of three runs, worst run in brackets:

| Page | Performance | Accessibility | Best practices | SEO | Vitals |
|---|---|---|---|---|---|
| `/` | 98 (98) | 100 | 100 | 100 | 1.9 s LCP · 130 ms TBT · 0 CLS |
| `/tenders?q=construction` | 99 (97) | 100 | 100 | 100 | 2.0 s LCP · 150 ms TBT · 0 CLS |
| `/tenders/TR-000733` | 99 (98) | 100 | 100 | 100 | 1.9 s LCP · 130 ms TBT · 0 CLS |
| `/alerts` | 98 (97) | 100 | 100 | n/a — deliberately `noindex` | 1.6 s LCP · 180 ms TBT · 0 CLS |

`/alerts` scores 63 for SEO and that is the correct outcome: it is a private page
and carries `noindex`, so the runner asserts the directive is present instead of
asserting a score.

## What the audits found, and what was changed

1. **`color-contrast` on the "No published deadline" badge** (serious). `.badge.muted`
   used `opacity: 0.75`, which pushed `#94a3b8` to roughly 3.8:1 on the card — under
   the 4.5:1 minimum for 11 px text. The "quieter" look is now carried by a dashed
   border instead of transparency.
2. **`link-in-text-block` on "Sign in to get alerts"** (serious). Inline links were
   coloured but not underlined until hover, so an inline link was distinguishable
   from surrounding text by colour alone. All `.link` elements are underlined at rest.
3. **`aria-allowed-role` on the filter chips** (minor). `<a role="listitem">` inside
   `<div role="list">` is not a list. The chips are now a real `<ul>`/`<li>`, so a
   screen reader announces "list of 3 items" instead of nothing.
4. **`landmark-one-main` and `region` on `/login`** (moderate). The sign-in card was
   the entire document: no `<main>`, and seven text nodes outside any landmark.
5. **`heading-order` on four pages** (moderate). Cards and list rows were `<h3>` with
   no `<h2>` above them, so the heading outline jumped a level on the pages a reader
   is most likely to skim.
6. **No skip link.** The nav is first in the tab order on every page, so a keyboard
   user stepped through it (and its five links) on every navigation. Every page now
   carries a visually-hidden-until-focused skip link pointing at its content region.
7. **Touch target 22 px on the search clear button** (WCAG 2.2 §2.5.8 wants 24 px).
   Found by **Lighthouse only** — axe passed the page. Now 26 px.
8. **Canonical URL was relative** (`/tenders/TR-000733`). Next only emits an absolute
   canonical if `metadataBase` is set, and it was not. Lighthouse refuses a relative
   canonical; Google has accepted them for years but the Sitemap and `og:url` want
   absolute too. `metadataBase` now comes from `NEXT_PUBLIC_SITE_URL`.
9. **`<meta name="description">` was streamed after `</body>`.** This is the
   interesting one. The tender page's metadata is generated *from* the tender, so
   Next 15 streams it, flushing `<title>` and `<meta description>` at the end of the
   body; a browser hoists them into `<head>` and nobody notices. Anything reading the
   raw response — Lighthouse, a crawler that does not execute JS, a Slack or WhatsApp
   link unfurler — saw a page with no description at all. Next's default
   `htmlLimitedBots` list covers known search bots but not unfurlers, so the config
   now blocks metadata streaming unconditionally (`htmlLimitedBots: /.*/`), costing a
   few milliseconds of TTFB.
   *Note: the option is top-level in Next 15.5.4; `experimental.htmlLimitedBots` is
   rejected with "Unrecognized key".*

## Honest limits

- These are single-host numbers against a nine-tender database, measured while the
  rest of the stack (API, worker, OCR sidecar) was also running on the same CPU.
  Performance scores move ±2 points between runs; the median of three is reported and
  the worst run is printed next to it rather than dropped.
- axe-core cannot judge whether a heading *describes* the thing under it, and it
  cannot catch a focus trap inside a dialog. No automated tool can. The keyboard
  checks in `web/e2e/a11y.py` cover the two things axe does not: that the first
  <kbd>Tab</kbd> lands on something visible and named, and that the skip link works.
- Nothing here has been checked with a real screen reader (NVDA, VoiceOver). That is
  the next step for a claim stronger than "no automated violations", and this document
  deliberately does not make that stronger claim.

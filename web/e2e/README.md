# End-to-end smoke test

One test over the path a bidder walks: search → filter → detail → official link.

```bash
# from web/, with the site running (npm start, or the standalone server on :3000)
python3 e2e/smoke.py
BASE=http://127.0.0.1:3000 python3 e2e/smoke.py    # explicit
```

It is not in `npm test` because it needs a running site *and* a running API with
seeded data; it belongs in CI after the deploy step, not in the unit run. On
failure it writes a full-page screenshot to `e2e/screenshots/` and prints the URL
it was on, which is usually enough to tell a slow API from a broken selector.

Dependencies: `pip install playwright && playwright install chromium`.

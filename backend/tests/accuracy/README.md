# The 100-record labelled set

`records.jsonl` holds the input — the issuer name, title, published and closing
date strings and the original URL, exactly as they were captured or as a portal
publishes them. `labels.jsonl` holds the ground truth for the same ids: which
organisation it is, which Pakistan day the deadline falls on (or none), the
original URL, and a duplicate group when two records are the same tender.

The numbers these produce are in [`docs/ACCURACY.md`](../../../docs/ACCURACY.md).

## How records were chosen

| Provenance | Count | Origin |
|---|---|---|
| `real` | 52 | 48 notices lifted from a captured `cda.gov.pk/tenders` page and 4 from the NUST Quetta extension notice. Titles, dates and links are byte-for-byte what the portal served. |
| `curated` | 48 | Formats and issuer names the two captures do not contain: 12 issuer-name spellings, 30 closing-date strings (including "as per schedule" and an empty cell) and 3 cross-posted duplicate pairs. |

The split matters: the curated half covers the formats a two-page capture cannot,
and every curated record says so in its `provenance` field, so nobody has to guess
how much of a percentage came from real pages.

## The rules the labels follow

- **Dates are Pakistan days.** `18 Dec, 2026` labels as `2026-12-18` and is stored
  as `19:00Z` on the 17th. The label records the day a reader sees.
- **No published date means no deadline.** Fifty-one records state none of their
  own; their label is empty and the correct pipeline behaviour is to leave the
  field unset. Inventing a plausible date is the failure mode this catches.
- **A closing time is not an opening time.** NUST prints both
  (`18 March 2020 at 1430 hours/1500 hours`); the deadline is the first.
- **`https://` only, unchanged.** A rewritten canonical link is a different URL
  from the one the portal published and fails the link check.

## Adding records

Append the same `id` to both files, keep the set at 100 or update the count in
`TestLabelledSetIsWellFormed`, and re-run:

```sh
cd backend
export LD_LIBRARY_PATH=/usr/lib/x86_64-linux-gnu
TEST_DATABASE_URL="postgres:///tenderradar?host=/tmp/pgsock&port=55432&user=tenderradar_app" \
  go run ./cmd/accuracy -dir tests/accuracy -out ../docs/ACCURACY.md -fail-on-thresholds
```

`go test ./internal/ingestion -run TestLabelledSet` re-checks the same claims
without needing a database (it skips the organisation resolver, which needs one).

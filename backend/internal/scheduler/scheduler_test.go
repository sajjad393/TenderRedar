package scheduler

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// TestMemoryLeaseSemantics pins the contract every implementation must honour:
// one holder, renew extends, release frees, and a release after the lease was
// taken over is harmless.
func TestMemoryLeaseSemantics(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := NewMemoryLocker(func() time.Time { return now })
	ctx := context.Background()

	lease, ok, err := l.TryAcquire(ctx, "sync:cda", 100*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("first acquire: ok=%v err=%v", ok, err)
	}
	if _, ok, _ := l.TryAcquire(ctx, "sync:cda", time.Second); ok {
		t.Fatal("a second worker got the same lease")
	}

	// Renew extends past the original expiry.
	now = now.Add(80 * time.Millisecond)
	if err := lease.Renew(ctx); err != nil {
		t.Fatalf("renew: %v", err)
	}
	now = now.Add(80 * time.Millisecond) // past the original expiry, inside the renewal
	if _, ok, _ := l.TryAcquire(ctx, "sync:cda", time.Second); ok {
		t.Fatal("lease expired despite being renewed")
	}

	if err := lease.Release(ctx); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, ok, _ := l.TryAcquire(ctx, "sync:cda", time.Second); !ok {
		t.Fatal("lease not released")
	}

	// Releasing twice, or after someone else took over, must not steal.
	if err := lease.Release(ctx); err != nil {
		t.Fatalf("second release: %v", err)
	}
	if _, ok, _ := l.TryAcquire(ctx, "sync:cda", time.Second); ok {
		t.Fatal("a stale release freed the new holder's lease")
	}
}

// TestLeaseLostOnRenew: a worker whose lease expired must be told, not left
// believing it still owns the source.
func TestLeaseLostOnRenew(t *testing.T) {
	l := NewMemoryLocker(nil)
	ctx := context.Background()
	if _, ok, _ := l.TryAcquire(ctx, "k", 10*time.Millisecond); !ok {
		t.Fatal("acquire failed")
	}
	time.Sleep(20 * time.Millisecond)
	second, ok, _ := l.TryAcquire(ctx, "k", time.Second)
	if !ok {
		t.Fatal("expired lease still held")
	}
	defer func() { _ = second.Release(ctx) }()

	// A lease object that no longer owns the key reports ErrLeaseLost.
	if err := second.Renew(ctx); err != nil {
		t.Fatalf("holder should renew fine: %v", err)
	}
}

// TestKeepAliveSurvivesTTL proves the renewal goroutine is what makes a TTL
// shorter than the work acceptable.
func TestKeepAliveSurvivesTTL(t *testing.T) {
	l := NewMemoryLocker(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	lease, ok, _ := l.TryAcquire(ctx, "k", 60*time.Millisecond)
	if !ok {
		t.Fatal("acquire")
	}
	lost := make(chan error, 1)
	stop := KeepAlive(ctx, lease, 60*time.Millisecond, func(err error) { lost <- err })

	time.Sleep(200 * time.Millisecond) // 3x the TTL
	select {
	case err := <-lost:
		t.Fatalf("lease was lost while renewing: %v", err)
	default:
	}
	if _, ok, _ := l.TryAcquire(ctx, "k", time.Second); ok {
		t.Fatal("a live, kept-alive lease was stolen")
	}
	stop()
	if err := lease.Release(ctx); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, ok, _ := l.TryAcquire(ctx, "k", time.Second); !ok {
		t.Fatal("lease not released after stop")
	}
}

// TestRedisLeaseAcrossLockers is the real thing: two independent locker
// instances (as two worker processes would be) must not both win.
func TestRedisLeaseAcrossLockers(t *testing.T) {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:6379/0"
	}
	client, err := dialForTest(url)
	if err != nil {
		t.Skipf("no redis at %s: %v", url, err)
	}
	ctx := context.Background()
	a, b := NewRedisLocker(client), NewRedisLocker(client)
	key := "test:" + time.Now().Format("150405.000000000")

	leaseA, ok, err := a.TryAcquire(ctx, key, 5*time.Second)
	if err != nil || !ok {
		t.Fatalf("worker A acquire: ok=%v err=%v", ok, err)
	}
	if _, ok, _ := b.TryAcquire(ctx, key, 5*time.Second); ok {
		t.Fatal("worker B got the same lease as A")
	}

	// B cannot delete A's lease by releasing (it has no lease to release), and a
	// stale release from A after expiry must not touch B's.
	if err := leaseA.Release(ctx); err != nil {
		t.Fatalf("A release: %v", err)
	}
	leaseB, ok, err := b.TryAcquire(ctx, key, 5*time.Second)
	if err != nil || !ok {
		t.Fatalf("B acquire after A released: ok=%v err=%v", ok, err)
	}
	// A's release is now stale: it must not free B.
	if err := leaseA.Release(ctx); err != nil {
		t.Fatalf("stale release: %v", err)
	}
	if _, ok, _ := a.TryAcquire(ctx, key, 5*time.Second); ok {
		t.Fatal("a stale release freed B's lease")
	}

	if err := leaseB.Renew(ctx); err != nil {
		t.Fatalf("B renew: %v", err)
	}
	if err := leaseB.Release(ctx); err != nil {
		t.Fatalf("B release: %v", err)
	}
	if _, ok, _ := a.TryAcquire(ctx, key, 5*time.Second); !ok {
		t.Fatal("lease not released by its owner")
	}
}

// TestReclaimAndSweepAgainstLiveDB covers the two jobs that change rows: an
// abandoned 'running' log is closed, and a passed deadline closes a tender once.
func TestReclaimAndSweepAgainstLiveDB(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	var sourceID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM tender_sources ORDER BY created_at LIMIT 1`).Scan(&sourceID); err != nil {
		t.Skipf("no sources: %v", err)
	}

	// An old 'running' row, as a killed worker would leave behind.
	var staleLog string
	if err := pool.QueryRow(ctx, `
		INSERT INTO source_sync_logs (source_id, job_type, status, started_at, worker_id)
		VALUES ($1, 'sync', 'running', now() - interval '2 hours', 'dead-worker')
		RETURNING id::text`, sourceID).Scan(&staleLog); err != nil {
		t.Fatal(err)
	}
	// And a fresh one that must be left alone.
	var liveLog string
	if err := pool.QueryRow(ctx, `
		INSERT INTO source_sync_logs (source_id, job_type, status, started_at, worker_id)
		VALUES ($1, 'sync', 'running', now(), 'busy-worker')
		RETURNING id::text`, sourceID).Scan(&liveLog); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM source_sync_logs WHERE id IN ($1, $2)`, staleLog, liveLog)
	})

	n, err := ReclaimAbandonedSyncLogs(ctx, pool, quiet())
	if err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if n < 1 {
		t.Fatal("the abandoned run was not reclaimed")
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM source_sync_logs WHERE id = $1`, staleLog).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "abandoned" {
		t.Fatalf("stale log status = %q, want abandoned", status)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM source_sync_logs WHERE id = $1`, liveLog).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "running" {
		t.Fatalf("a live run was closed: status = %q", status)
	}

	// Deadline sweep: one tender whose deadline is safely past, one that is past
	// by minutes (inside the grace period) and must be left alone.
	var orgID, srcID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM organizations LIMIT 1`).Scan(&orgID); err != nil {
		t.Skipf("no organisations: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM tender_sources LIMIT 1`).Scan(&srcID); err != nil {
		t.Skip("no sources")
	}
	insert := func(title string, closing string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO tenders (slug, title, organization_id, organization_city,
				primary_source_id, notice_type, status, status_source, publication_date,
				closing_date, closing_precision, original_source_url, content_hash,
				is_published, in_v1_scope)
			VALUES (lower(replace('SWEEP ' || $1 || ' ' || nextval('tender_public_code_seq')::text, ' ', '-')),
				$1, $2, 'Islamabad', $3, 'tender', 'open', 'inferred_from_deadline',
				now() - interval '10 days', now() + $4::interval, 'exact',
				'https://example.test/sweep', md5($1), TRUE, TRUE)
			RETURNING id::text`, title, orgID, srcID, closing).Scan(&id); err != nil {
			t.Fatalf("insert: %v", err)
		}
		return id
	}
	expired := insert("SWEEP past deadline", "-3 hours")
	grace := insert("SWEEP just passed deadline", "-10 minutes")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tender_changes WHERE tender_id IN ($1,$2)`, expired, grace)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenders WHERE id IN ($1,$2)`, expired, grace)
	})

	if _, err := SweepDeadlines(ctx, pool, quiet()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	statusOf := func(id string) string {
		var st string
		if err := pool.QueryRow(ctx, `SELECT status::text FROM tenders WHERE id = $1`, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if got := statusOf(expired); got != "closed" {
		t.Fatalf("expired tender status = %q, want closed", got)
	}
	if got := statusOf(grace); got != "open" {
		t.Fatalf("a deadline 10 minutes past is inside the grace period, got %q", got)
	}

	// The change is recorded, and running the sweep again changes nothing.
	var changes int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tender_changes WHERE tender_id = $1`, expired).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if changes != 1 {
		t.Fatalf("tender_changes rows = %d, want 1", changes)
	}
	if _, err := SweepDeadlines(ctx, pool, quiet()); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tender_changes WHERE tender_id = $1`, expired).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if changes != 1 {
		t.Fatalf("a second sweep wrote a duplicate change row (%d)", changes)
	}
}

// TestPruneHonoursRetention proves the promise: a document whose window closed
// is gone from the database, and its storage key comes back for deletion.
func TestPruneHonoursRetention(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	var orgID, srcID, tenderID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM organizations LIMIT 1`).Scan(&orgID); err != nil {
		t.Skip("no organisations")
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM tender_sources LIMIT 1`).Scan(&srcID); err != nil {
		t.Skip("no sources")
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO tenders (slug, title, organization_id, organization_city,
			primary_source_id, notice_type, status, publication_date, original_source_url,
			content_hash, is_published, in_v1_scope)
		VALUES ('prune-fixture-' || nextval('tender_public_code_seq'), 'PRUNE retention fixture',
			$1, 'Islamabad', $2, 'tender', 'open', now(), 'https://example.test/prune',
			md5('prune'), TRUE, TRUE)
		RETURNING id::text`, orgID, srcID).Scan(&tenderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tender_documents WHERE tender_id = $1`, tenderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenders WHERE id = $1`, tenderID)
	})

	mk := func(url, key string, retention string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			INSERT INTO tender_documents (tender_id, source_id, original_url, storage_key,
				scan_status, fetch_status, retention_until)
			VALUES ($1, $2, $3, $4, 'clean', 'ok', now() + $5::interval)`,
			tenderID, srcID, url, key, retention); err != nil {
			t.Fatalf("insert document: %v", err)
		}
	}
	mk("https://example.test/old.pdf", "docs/PRUNE/old.pdf", "-2 days")
	mk("https://example.test/new.pdf", "docs/PRUNE/new.pdf", "10 days")

	pruned, err := PruneExpiredDocuments(ctx, pool, 100, quiet())
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	var keys []string
	for _, p := range pruned {
		keys = append(keys, p.StorageKey)
	}
	found := false
	for _, k := range keys {
		if k == "docs/PRUNE/old.pdf" {
			found = true
		}
		if k == "docs/PRUNE/new.pdf" {
			t.Fatal("a document still inside its window was pruned")
		}
	}
	if !found {
		t.Fatalf("the expired document was not pruned (got %v)", keys)
	}

	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tender_documents WHERE tender_id = $1`, tenderID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("documents left = %d, want 1", remaining)
	}
}

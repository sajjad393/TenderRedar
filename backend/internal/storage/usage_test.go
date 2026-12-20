package storage

import (
	"strings"
	"testing"
)

func TestCollectUsageCountsStoredBytes(t *testing.T) {
	s, err := NewLocal(t.TempDir(), []byte("0123456789abcdef0123456789abcdef"), 1<<20)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := s.Put("docs/TR-000001/1", []byte("aaaa"), "application/pdf"); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := s.Put("docs/TR-000001/1", []byte("bbbbbb"), "application/pdf"); err != nil {
		t.Fatalf("put: %v", err)
	}
	// Identical bytes are content-addressed and must not be counted twice.
	if _, err := s.Put("docs/TR-000001/1", []byte("aaaa"), "application/pdf"); err != nil {
		t.Fatalf("put: %v", err)
	}

	usage, err := CollectUsage(s)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if usage.Files != 2 {
		t.Fatalf("files = %d, want 2 (dedupe)", usage.Files)
	}
	if usage.Bytes != 10 {
		t.Fatalf("bytes = %d, want 10", usage.Bytes)
	}

	// Calling it twice must not panic on duplicate Prometheus registration.
	if _, err := CollectUsage(s); err != nil {
		t.Fatalf("second collect: %v", err)
	}
}

func TestCapacityAlert(t *testing.T) {
	if msg, alert := CapacityAlert(100, 1000, 80); alert {
		t.Fatalf("10%% used should not alert: %s", msg)
	}
	msg, alert := CapacityAlert(850, 1000, 80)
	if !alert || !strings.Contains(msg, "85.0%") {
		t.Fatalf("alert = %v %q", alert, msg)
	}
	if _, alert := CapacityAlert(1<<40, 0, 80); alert {
		t.Fatal("an unknown volume size must not raise a false alarm")
	}
}

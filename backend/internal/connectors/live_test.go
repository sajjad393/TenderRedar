package connectors

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/tenderradar/backend/internal/sources"
)

func mustFetch(t *testing.T, url string) []byte {
	t.Helper()
	c := sources.NewClient(sources.DefaultPolicy("test"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	resp, err := c.Get(context.Background(), url)
	if err != nil {
		t.Fatalf("fetch %s: %v", url, err)
	}
	return resp.Body
}

func skipUnlessLive(t *testing.T) {
	t.Helper()
	if os.Getenv("TR_LIVE_TESTS") == "" {
		t.Skip("set TR_LIVE_TESTS=1 to run connector tests against live portals")
	}
}

func liveClient(t *testing.T) *sources.Client {
	t.Helper()
	return sources.NewClient(sources.DefaultPolicy("live"), slog.New(slog.NewTextHandler(os.Stderr, nil)))
}

func TestLiveCDAConnector(t *testing.T) {
	skipUnlessLive(t)
	src := NewCDA(liveClient(t))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := src.HealthCheck(ctx); err != nil {
		t.Fatalf("health check: %v", err)
	}
	rows, err := src.Fetch(ctx, time.Now().AddDate(0, 0, -30))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(rows) == 0 {
		t.Fatal("live fetch returned no rows")
	}
	t.Logf("CDA live rows: %d (first: %s)", len(rows), rows[0].Title)
}

func TestLiveNUSTConnector(t *testing.T) {
	skipUnlessLive(t)
	src := NewNUST(liveClient(t))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := src.HealthCheck(ctx); err != nil {
		t.Fatalf("health check: %v", err)
	}
	rows, err := src.Fetch(ctx, time.Time{})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	t.Logf("NUST live rows: %d", len(rows))
}

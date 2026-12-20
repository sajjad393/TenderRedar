package connectors

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden fixture files from current parser output")

// golden compares a parser's output against a checked-in JSON fixture. Run
// `go test ./internal/connectors -update` after an intentional parser change,
// and review the diff before committing it.
func golden(t *testing.T, name string, got any) {
	t.Helper()
	path := filepath.Join("fixtures", name)
	if *update {
		b, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("rewrote %s", path)
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden: %v (run with -update to create it)", err)
	}
	gotJSON, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	var wantAny, gotAny any
	if err := json.Unmarshal(want, &wantAny); err != nil {
		t.Fatalf("golden is not valid JSON: %v", err)
	}
	if err := json.Unmarshal(gotJSON, &gotAny); err != nil {
		t.Fatal(err)
	}
	norm := func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}
	if norm(wantAny) != norm(gotAny) {
		t.Fatalf("parser output differs from %s\n got: %s\nwant: %s", path, gotJSON, want)
	}
}

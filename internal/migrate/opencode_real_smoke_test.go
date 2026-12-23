package migrate

import (
	"context"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/diffsec/reverie/internal/memory"
)

// TestRealOpencodeDB_Smoke is an opt-in regression check against a real
// OpenCode v2 database (the developer's ~/.local/share/opencode/opencode.db).
// It is skipped unless REVERIE_OPENCODE_DB points at an existing file, so CI
// and upstream never touch user data. It verifies that a realistic corpus
// produces non-empty, budget-conforming digests for the majority of sessions
// and that the scanner copes with the real column/payload shapes.
func TestRealOpencodeDB_Smoke(t *testing.T) {
	path := os.Getenv("REVERIE_OPENCODE_DB")
	if path == "" {
		t.Skip("set REVERIE_OPENCODE_DB to run the real-database smoke test")
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("REVERIE_OPENCODE_DB=%q not usable: %v", path, err)
	}

	imp, store := newTestImporter(t)
	result, err := imp.ImportOpencodeDB(context.Background(), path)
	if err != nil {
		t.Fatalf("ImportOpencodeDB: %v", err)
	}

	if result.FilesScanned == 0 {
		t.Fatal("real database yielded zero sessions")
	}
	// A healthy OpenCode history is dominated by substantive sessions.
	minExpected := result.FilesScanned / 2
	if result.FactsCreated < minExpected {
		t.Errorf("facts created = %d of %d sessions scanned; want >= %d",
			result.FactsCreated, result.FilesScanned, minExpected)
	}
	if len(result.Errors) > 0 {
		t.Errorf("unexpected errors: %v", result.Errors[:min(len(result.Errors), 3)])
	}

	facts, err := store.ListFacts(context.Background(), memory.ListFilter{Limit: 10000})
	if err != nil {
		t.Fatalf("ListFacts: %v", err)
	}
	withHeader := 0
	for _, f := range facts {
		if !strings.HasPrefix(f.Content, "OpenCode session ") {
			t.Errorf("fact %s missing header prefix", f.ID)
		}
		if n := utf8.RuneCountInString(f.Content); n > opencodeDigestBudget {
			t.Errorf("fact %s exceeds digest budget: %d", f.ID, n)
		}
		if strings.Contains(f.Content, "[subagent]") || strings.Contains(f.Content, "[fork]") {
			withHeader++
		}
	}
	t.Logf("scanned=%d created=%d skipped=%d linked/non-top-level=%d",
		result.FilesScanned, result.FactsCreated, result.Skipped, withHeader)
}

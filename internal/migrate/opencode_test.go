package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/diffsec/reverie/internal/memory"
)

// --- fixture helpers -------------------------------------------------------

// createFixtureDB builds a minimal OpenCode v2-shaped SQLite database with
// the schema subset the scanner consults.
func createFixtureDB(t *testing.T, withPartsTable bool) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open fixture db: %v", err)
	}
	stmts := []string{
		`CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY,
			parent_id TEXT,
			fork_session_id TEXT,
			directory TEXT NOT NULL DEFAULT '',
			title TEXT,
			time_created INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE session_message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			type TEXT NOT NULL DEFAULT '',
			seq INTEGER NOT NULL,
			data TEXT NOT NULL
		)`,
	}
	if withPartsTable {
		stmts = append(stmts, `CREATE TABLE session_part (
			message_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			ordinal INTEGER NOT NULL,
			type TEXT NOT NULL DEFAULT '',
			data TEXT NOT NULL
		)`)
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("create fixture table: %v", err)
		}
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func insertSession(t *testing.T, db *sql.DB, id, parentID, forkID, directory, title string, timeMillis int64) {
	t.Helper()
	_, err := db.Exec(
		`INSERT INTO session_v2 (id, parent_id, fork_session_id, directory, title, time_created)
		 VALUES (?, NULLIF(?,''), NULLIF(?,''), ?, NULLIF(?,''), ?)`,
		id, parentID, forkID, directory, title, timeMillis,
	)
	if err != nil {
		t.Fatalf("insert session %s: %v", id, err)
	}
}

func insertMessage(t *testing.T, db *sql.DB, id, sessionID, msgType string, seq int, data string) {
	t.Helper()
	if _, err := db.Exec(
		`INSERT INTO session_message (id, session_id, type, seq, data) VALUES (?, ?, ?, ?, ?)`,
		id, sessionID, msgType, seq, data,
	); err != nil {
		t.Fatalf("insert message %s: %v", id, err)
	}
}

func insertPart(t *testing.T, db *sql.DB, messageID, sessionID string, ordinal int, ptype, data string) {
	t.Helper()
	if _, err := db.Exec(
		`INSERT INTO session_part (message_id, session_id, ordinal, type, data) VALUES (?, ?, ?, ?, ?)`,
		messageID, sessionID, ordinal, ptype, data,
	); err != nil {
		t.Fatalf("insert part: %v", err)
	}
}

// userText renders the flat-text payload real OpenCode user messages carry.
func userText(text string) string {
	return fmt.Sprintf(`{"time":{"created":1},"text":%q,"files":[]}`, text)
}

// assistantInline renders an assistant message with inline content pieces.
func assistantInline(pieces string) string {
	return `{"time":{"created":1},"content":` + pieces + `}`
}

// --- scan tests ------------------------------------------------------------

func TestScanOpencodeDB_KindsAndOrder(t *testing.T) {
	db := createFixtureDB(t, true)

	insertSession(t, db, "ses_new", "", "", "/proj/alpha", "Alpha work", 3000)
	insertSession(t, db, "ses_old", "", "", "/proj/beta", "", 1000)
	insertSession(t, db, "ses_child", "ses_old", "", "/proj/beta", "subtask", 2000)
	insertSession(t, db, "ses_fork", "", "ses_old", "/proj/beta", "experiment", 2000)

	scans, _, err := scanOpencodeDB(fixturePath(t, db))
	if err != nil {
		t.Fatalf("scanOpencodeDB: %v", err)
	}

	if len(scans) != 4 {
		t.Fatalf("scans = %d, want 4", len(scans))
	}

	// Ordered by time_created asc, then id: 1000(old,beta-fork/child tie-break by id)...
	got := make([]string, 0, len(scans))
	kinds := map[string]string{}
	for _, s := range scans {
		got = append(got, s.Session.ID)
		kinds[s.Session.ID] = s.Session.Kind
	}
	wantSeq := []string{"ses_old", "ses_child", "ses_fork", "ses_new"} // child,fork share ts=2000; id order: child < fork
	if strings.Join(got, ",") != strings.Join(wantSeq, ",") {
		t.Errorf("order = %v, want %v", got, wantSeq)
	}

	wantKinds := map[string]string{
		"ses_old":   kindTopLevel,
		"ses_child": kindSubagent,
		"ses_fork":  kindFork,
		"ses_new":   kindTopLevel,
	}
	for id, want := range wantKinds {
		if kinds[id] != want {
			t.Errorf("session %s kind = %q, want %q", id, kinds[id], want)
		}
	}

	// Untitled sessions fall back to a sentinel in the header, dates are UTC.
	for _, s := range scans {
		if s.Session.ID == "ses_old" {
			if !s.Session.TimeCreated.Equal(time.UnixMilli(1000).UTC()) {
				t.Errorf("ses_old TimeCreated = %v", s.Session.TimeCreated)
			}
			h := buildOpencodeHeader(s.Session)
			if !strings.Contains(h, `"(untitled)"`) || !strings.Contains(h, "started 1970-01-01") {
				t.Errorf("unexpected header for untitled session: %s", h)
			}
		}
	}
}

func TestScanOpencodeDB_InlineContent(t *testing.T) {
	db := createFixtureDB(t, true)
	insertSession(t, db, "ses_a", "", "", "/p", "A", 1)
	insertMessage(t, db, "m1", "ses_a", "user", 1, userText("hello  there"))
	insertMessage(t, db, "m2", "ses_a", "assistant", 2, assistantInline(`[{"type":"text","text":"hi"},{"type":"tool","text":"IGNORED"}]`))
	insertMessage(t, db, "m3", "ses_a", "system", 3, assistantInline(`[{"type":"text","text":"IGNORED"}]`))
	insertMessage(t, db, "m4", "ses_a", "user", 4, `{not json`)
	insertMessage(t, db, "mx", "ses_unknown", "user", 1, userText("orphan"))

	scans, _, err := scanOpencodeDB(fixturePath(t, db))
	if err != nil {
		t.Fatalf("scanOpencodeDB: %v", err)
	}
	if len(scans) != 1 || len(scans[0].Lines) != 2 {
		t.Fatalf("got %d scans, first has %d lines; want 1 scan / 2 lines", len(scans), len(scans[0].Lines))
	}
	if scans[0].Lines[0] != (opencodeLine{Role: "user", Text: "hello there"}) {
		t.Errorf("line 0 = %+v", scans[0].Lines[0])
	}
	if scans[0].Lines[1] != (opencodeLine{Role: "assistant", Text: "hi"}) {
		t.Errorf("line 1 = %+v (tool text must be excluded)", scans[0].Lines[1])
	}
}

func TestScanOpencodeDB_SplitPartsFillSlots(t *testing.T) {
	db := createFixtureDB(t, true)
	insertSession(t, db, "ses_b", "", "", "/p", "B", 1)
	// 2.4-style: assistant rows carry empty content, text lives in parts.
	insertMessage(t, db, "m1", "ses_b", "user", 1, userText("do the thing"))
	insertMessage(t, db, "m2", "ses_b", "assistant", 2, assistantInline(`[]`))
	insertPart(t, db, "m2", "ses_b", 0, "text", `{"text":"part one "}`)
	insertPart(t, db, "m2", "ses_b", 1, "tool", `{"state":{"input":"NOISE"}}`)
	insertPart(t, db, "m2", "ses_b", 2, "text", `{"text":"part two"}`)
	// Split parts arriving after inline text are prepended to it (upstream reader).
	insertMessage(t, db, "m3", "ses_b", "assistant", 3, assistantInline(`[{"type":"text","text":" trailing inline"}]`))
	insertPart(t, db, "m3", "ses_b", 0, "text", `{"text":"leading part"}`)

	scans, _, err := scanOpencodeDB(fixturePath(t, db))
	if err != nil {
		t.Fatalf("scanOpencodeDB: %v", err)
	}
	lines := scans[0].Lines
	want := []opencodeLine{
		{Role: "user", Text: "do the thing"},
		{Role: "assistant", Text: "part one part two"},
		{Role: "assistant", Text: "leading part trailing inline"},
	}
	if len(lines) != len(want) {
		t.Fatalf("lines = %+v, want %+v", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("line %d = %+v, want %+v", i, lines[i], want[i])
		}
	}
}

func TestScanOpencodeDB_NoPartsTable(t *testing.T) {
	db := createFixtureDB(t, false) // legacy 2.0-2.3 shape
	insertSession(t, db, "ses_c", "", "", "/p", "C", 1)
	insertMessage(t, db, "m1", "ses_c", "user", 1, userText("still fine"))

	scans, _, err := scanOpencodeDB(fixturePath(t, db))
	if err != nil {
		t.Fatalf("scanOpencodeDB without parts table: %v", err)
	}
	if len(scans) != 1 || len(scans[0].Lines) != 1 {
		t.Fatalf("got %+v", scans)
	}
}

func TestScanOpencodeDB_Errors(t *testing.T) {
	// Missing table → descriptive error.
	db := createFixtureDB(t, false)
	plain := fixturePath(t, db)
	if _, err := db.Exec(`DROP TABLE session_message`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, _, err := scanOpencodeDB(plain)
	if err == nil || !strings.Contains(err.Error(), "session_message") {
		t.Fatalf("err = %v, want complaint about missing session_message", err)
	}

	// Garbage file → open/read error.
	garbage := filepath.Join(t.TempDir(), "garbage.db")
	if err := os.WriteFile(garbage, []byte("definitely not sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := scanOpencodeDB(garbage); err == nil {
		t.Fatal("expected error for non-sqlite file, got nil")
	}
}

// --- digest tests ----------------------------------------------------------

func TestBuildOpencodeFactBody_HeaderAndLines(t *testing.T) {
	sess := OpencodeSession{
		ID:          "ses_d",
		Title:       `Say "hi"`,
		Directory:   "/home/jay/code/x",
		Kind:        kindSubagent,
		TimeCreated: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC),
	}
	body := buildOpencodeFactBody(sess, []opencodeLine{
		{Role: "user", Text: "please fix\tthe  build"},
		{Role: "assistant", Text: "done"},
	})
	for _, want := range []string{
		`OpenCode session "Say \"hi\"" in /home/jay/code/x, started 2026-05-01 [subagent]:`,
		"user: please fix the build",
		"assistant: done",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q; got:\n%s", want, body)
		}
	}
}

func TestBuildOpencodeFactBody_Empty(t *testing.T) {
	sess := OpencodeSession{ID: "ses_e"}
	if got := buildOpencodeFactBody(sess, nil); got != "" {
		t.Errorf("empty transcript body = %q, want \"\"", got)
	}
	if got := buildOpencodeFactBody(sess, []opencodeLine{{Role: "user", Text: "   "}}); got != "" {
		t.Errorf("whitespace-only body = %q, want \"\"", got)
	}
}

func TestBuildOpencodeFactBody_CapsAndDeterminism(t *testing.T) {
	lines := make([]opencodeLine, 0, 300)
	for i := range 300 {
		lines = append(lines, opencodeLine{
			Role: "user",
			Text: strings.Repeat(fmt.Sprintf("turn-%03d-", i), 12), // ~144 chars each
		})
	}

	a := buildOpencodeFactBody(OpencodeSession{ID: "s", Title: "long"}, lines)
	b := buildOpencodeFactBody(OpencodeSession{ID: "s", Title: "long"}, lines)
	if a != b {
		t.Fatal("digest not deterministic across builds")
	}
	if n := utf8.RuneCountInString(a); n > opencodeDigestBudget {
		t.Fatalf("digest budget blown: %d > %d", n, opencodeDigestBudget)
	}
	if !strings.Contains(a, "turn-000-") {
		t.Error("head of transcript dropped from digest")
	}
	if !strings.Contains(a, "turn-299-") {
		t.Error("tail of transcript dropped from digest")
	}
	if !strings.Contains(a, "turns elided") {
		t.Error("elision marker missing")
	}

	// Oversized single message is clamped, not fatal.
	huge := buildOpencodeFactBody(OpencodeSession{ID: "s"}, []opencodeLine{
		{Role: "user", Text: strings.Repeat("é", 5000)},
	})
	if n := utf8.RuneCountInString(huge); n > opencodeDigestBudget {
		t.Fatalf("huge-message digest blew budget: %d", n)
	}

	// Degenerate header (outsized user-controlled title/directory) must still
	// respect the budget on the tiny-budget path.
	deg := buildOpencodeFactBody(OpencodeSession{
		ID:        "s",
		Title:     strings.Repeat("T", 20000),
		Directory: strings.Repeat("/d", 10000),
	}, []opencodeLine{{Role: "user", Text: "tail line"}})
	if n := utf8.RuneCountInString(deg); n > opencodeDigestBudget {
		t.Fatalf("degenerate-header digest blew budget: %d", n)
	}
}

// --- resolver tests --------------------------------------------------------

func TestResolveOpencodeDB(t *testing.T) {
	cases := []struct {
		name      string
		xdg       string
		envDB     string
		home      string
		want      string
		wantError bool
	}{
		{name: "fallback to ~/.local/share", home: "/home/jay", want: "/home/jay/.local/share/opencode/opencode.db"},
		{name: "XDG honoured", xdg: "/xdg/data", want: "/xdg/data/opencode/opencode.db"},
		{name: "absolute OPENCODE_DB wins", xdg: "/xdg/data", envDB: "/srv/oc.db", want: "/srv/oc.db"},
		{name: "relative OPENCODE_DB under data dir", xdg: "/xdg/data", envDB: "custom.db", want: "/xdg/data/opencode/custom.db"},
		{name: "relative under home fallback", home: "/home/jay", envDB: "chan.db", want: "/home/jay/.local/share/opencode/chan.db"},
		{name: "memory placeholder rejected", envDB: ":memory:", wantError: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", tc.xdg)
			t.Setenv("OPENCODE_DB", tc.envDB)
			t.Setenv("HOME", tc.home)

			got, err := ResolveOpencodeDB()
			if tc.wantError {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// --- end-to-end import tests ----------------------------------------------

func TestImportOpencodeDB_EndToEnd(t *testing.T) {
	db := createFixtureDB(t, true)
	plain := fixturePath(t, db)

	insertSession(t, db, "ses_ok1", "", "", "/p", "First", 1000)
	insertMessage(t, db, "m1", "ses_ok1", "user", 1, userText("plan the refactor"))
	insertMessage(t, db, "m2", "ses_ok1", "assistant", 2, assistantInline(`[]`))
	insertPart(t, db, "m2", "ses_ok1", 0, "text", `{"text":"refactor planned"}`)

	insertSession(t, db, "ses_ok2", "ses_ok1", "", "/p/q", "Child", 2000)
	insertMessage(t, db, "m3", "ses_ok2", "user", 1, userText("execute it"))

	insertSession(t, db, "ses_empty", "", "", "/p", "Empty", 3000) // no messages at all

	db.Close()

	imp, store := newTestImporter(t)
	ctx := context.Background()

	result, err := imp.ImportOpencodeDB(ctx, plain)
	if err != nil {
		t.Fatalf("ImportOpencodeDB: %v", err)
	}
	if result.FilesScanned != 3 {
		t.Errorf("FilesScanned = %d, want 3", result.FilesScanned)
	}
	if result.FactsCreated != 2 {
		t.Errorf("FactsCreated = %d, want 2 (empty session must be skipped)", result.FactsCreated)
	}
	if len(result.Errors) != 0 {
		t.Errorf("Errors = %v, want none", result.Errors)
	}

	facts, err := store.ListFacts(ctx, memory.ListFilter{Limit: 100})
	if err != nil {
		t.Fatalf("ListFacts: %v", err)
	}
	bySource := map[string]string{}
	for _, f := range facts {
		bySource[f.Source] = f.Content
		if !containsTag(f.Tags, "opencode") {
			t.Errorf("fact %s missing opencode tag (tags=%v)", f.ID, f.Tags)
		}
	}
	childContent, ok := bySource["migrated:opencode/ses_ok2"]
	if !ok {
		t.Fatalf("sources = %v", keysOf(bySource))
	}
	if !strings.Contains(childContent, "[subagent]") || !strings.Contains(childContent, "execute it") {
		t.Errorf("child fact content unexpected: %s", childContent)
	}
	firstContent := bySource["migrated:opencode/ses_ok1"]
	if !strings.Contains(firstContent, "refactor planned") {
		t.Errorf("split-part text missing from fact: %s", firstContent)
	}

	// Idempotence: identical digests hash-match and get skipped.
	result2, err := imp.ImportOpencodeDB(ctx, plain)
	if err != nil {
		t.Fatalf("second ImportOpencodeDB: %v", err)
	}
	if result2.FactsCreated != 0 || result2.Skipped != 2 {
		t.Errorf("rerun: created=%d skipped=%d, want 0/2", result2.FactsCreated, result2.Skipped)
	}
}

func TestImportOpencodeDB_MissingFile(t *testing.T) {
	imp, _ := newTestImporter(t)
	_, err := imp.ImportOpencodeDB(context.Background(), filepath.Join(t.TempDir(), "nope.db"))
	if err == nil {
		t.Fatal("expected error for missing database, got nil")
	}
}

// --- misc helpers ---------------------------------------------------------

// fixturePath recovers the on-disk path of a just-created fixture DB. The
// helper opens via a temp path; reopening by the same route is cheaper than
// threading the path through, and scanOpencodeDB only needs the file.
func fixturePath(t *testing.T, db *sql.DB) string {
	t.Helper()
	var name string
	if err := db.QueryRow(`PRAGMA database_list`).Scan(new(int), new(sql.NullString), &name); err != nil {
		t.Fatalf("PRAGMA database_list: %v", err)
	}
	return name
}

func containsTag(tags []string, want string) bool {
	for _, tag := range tags {
		if tag == want {
			return true
		}
	}
	return false
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// OpenCode history import: reads OpenCode v2 SQLite session stores
// (opencode.db) and converts each session into one L2 semantic fact,
// mirroring the Claude Code auto-memory import.
//
// OpenCode v2 keeps every session in a single SQLite database at
// $XDG_DATA_HOME/opencode/opencode.db (~/.local/share/opencode/opencode.db
// by default), overridable via OPENCODE_DB. Only sessions written by
// OpenCode 2.x are visible there; the pre-2.x per-project JSON trees under
// storage/ are not read. Tables consulted (see upstream session schema):
//
// session_v2      one row per session (id, parent_id, fork_session_id,
//
//	                directory, title, time_created in epoch millis)
//	session_message ordered conversation turns; the discriminator is the
//	                `type` COLUMN ('user', 'assistant', plus noise types like
//	                'synthetic'/'idle'/'compaction' which are skipped). User
//	                text rides in data.text; assistant data.content[] is often
//	                empty because the writer splits text into session_part.
//	session_part    assistant (and occasionally other) content split out of
//	                messages since OpenCode 2.4; rows carry a `type` column
//	                ('text' among 'tool'/'reasoning'/…) and JSON data with
//	                the text. Optional — absent tables mean "no split parts".
package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const (
	// opencodeLineMaxRunes caps any single message after collapsing whitespace,
	// so one pathological blob cannot monopolise the digest budget.
	opencodeLineMaxRunes = 500

	// opencodeDigestBudget is the rune ceiling for the generated fact content
	// (header + conversation excerpt). Long sessions keep the opening and the
	// conclusion; the middle is elided with a count marker. Deterministic for
	// identical inputs so content-hash dedup survives re-imports.
	opencodeDigestBudget = 6000
)

// Session kinds derived from session_v2 linkage columns.
const (
	kindTopLevel = "top-level"
	kindSubagent = "subagent"
	kindFork     = "fork"
)

// OpencodeSession describes one session_v2 row.
type OpencodeSession struct {
	ID          string
	Title       string
	Directory   string
	Kind        string // kindTopLevel, kindSubagent or kindFork
	TimeCreated time.Time
}

// opencodeLine is one role-prefixed conversation turn.
type opencodeLine struct {
	Role string // "user" or "assistant"
	Text string
}

// opencodeScan pairs a session with its text transcript.
type opencodeScan struct {
	Session OpencodeSession
	Lines   []opencodeLine
}

// ResolveOpencodeDB returns the path of the OpenCode v2 SQLite database,
// honouring OPENCODE_DB (absolute, or relative to the data directory) and
// XDG_DATA_HOME, with ~/.local/share/opencode as the fallback. Non-standard
// release channels use opencode-<channel>.db; pass that path explicitly
// via --opencode-db when needed.
func ResolveOpencodeDB() (string, error) {
	dataDir, err := opencodeDataDir()
	if err != nil {
		return "", err
	}
	if p := os.Getenv("OPENCODE_DB"); p != "" {
		if p == ":memory:" {
			return "", errors.New("OPENCODE_DB is set to \":memory:\"; an in-memory OpenCode database cannot be read from disk")
		}
		if filepath.IsAbs(p) {
			return p, nil
		}
		return filepath.Join(dataDir, p), nil
	}
	return filepath.Join(dataDir, "opencode.db"), nil
}

// opencodeDataDir returns OpenCode's data directory ($XDG_DATA_HOME/opencode
// when XDG_DATA_HOME is set to a non-empty value, else ~/.local/share/opencode).
func opencodeDataDir() (string, error) {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "opencode"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("determine home directory: %w", err)
	}
	return filepath.Join(home, ".local", "share", "opencode"), nil
}

// scanOpencodeDB opens an OpenCode v2 database (read-only in spirit — only
// SELECT statements are issued) and returns every session in creation order
// with its extracted text transcript, plus a tally of rows that could not be
// scanned (skipped, not fatal). Sessions with no textual content are
// returned too — callers decide whether to skip them.
func scanOpencodeDB(dbPath string) ([]opencodeScan, int, error) {
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, 0, fmt.Errorf("open opencode database %q: %w", dbPath, err)
	}
	defer sqlDB.Close()

	if err := requireTables(sqlDB, "session_v2", "session_message"); err != nil {
		return nil, 0, fmt.Errorf("opencode database %q: %w", dbPath, err)
	}

	dropped := 0
	scans, err := loadScans(sqlDB, &dropped)
	if err != nil {
		return nil, 0, fmt.Errorf("read opencode sessions from %q: %w", dbPath, err)
	}
	return scans, dropped, nil
}

// requireTables verifies the named tables exist in sqlite_master.
func requireTables(sqlDB *sql.DB, names ...string) error {
	for _, name := range names {
		var count int
		err := sqlDB.QueryRow(
			"SELECT COUNT(*) FROM sqlite_master WHERE type IN ('table','view') AND name = ?", name,
		).Scan(&count)
		if err != nil {
			return fmt.Errorf("inspect sqlite_master: %w", err)
		}
		if count == 0 {
			return fmt.Errorf("missing %q table — is this an OpenCode 2.x database? "+
				"(start OpenCode once so it migrates, or point --opencode-db at the right file)", name)
		}
	}
	return nil
}

// transcriptSlot is one message turn remembered while waiting for its
// split-part text (if any) to arrive. Order within a session is preserved.
type transcriptSlot struct {
	msgID  string
	role   string // "user" or "assistant"
	inline string
}

// loadScans reads sessions, messages and (when present) split parts, then
// assembles per-session transcripts ordered by time_created, id. droppedRows
// accumulates per-row scan failures (NULL/type drift despite COALESCE): they
// are skipped rather than aborting the run. Only query/iteration faults are
// returned as errors.
func loadScans(sqlDB *sql.DB, droppedRows *int) ([]opencodeScan, error) {
	rows, err := sqlDB.Query(
		`SELECT id,
		        COALESCE(parent_id, ''), COALESCE(fork_session_id, ''),
		        COALESCE(directory, ''), COALESCE(title, ''),
		        COALESCE(time_created, 0)
		 FROM session_v2
		 ORDER BY time_created ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("query session_v2: %w", err)
	}

	var order []string
	sessions := map[string]OpencodeSession{}
	for rows.Next() {
		var (
			id         string
			parentID   string
			forkID     string
			directory  string
			title      string
			timeMillis int64
		)
		if err := rows.Scan(&id, &parentID, &forkID, &directory, &title, &timeMillis); err != nil {
			// A single unreadable row must not abort the whole import; the
			// run continues and reports the tally at the end.
			*droppedRows++
			continue
		}
		sess := OpencodeSession{
			ID:        id,
			Title:     strings.TrimSpace(title),
			Directory: directory,
			Kind:      kindTopLevel,
		}
		switch {
		case parentID != "":
			sess.Kind = kindSubagent
		case forkID != "":
			sess.Kind = kindFork
		}
		if timeMillis > 0 {
			sess.TimeCreated = time.UnixMilli(timeMillis).UTC()
		}
		order = append(order, id)
		sessions[id] = sess
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate session_v2 rows: %w", err)
	}
	rows.Close()

	// Split parts (OpenCode >= 2.4) are optional; when the table is absent the
	// transcripts come purely from inline message content.
	partText, err := loadSplitParts(sqlDB, droppedRows)
	if err != nil {
		return nil, err
	}

	// Inline message content. Real-world shapes vary across versions: user
	// turns carry a flat data.text string, assistant turns carry content[]
	// pieces which are frequently empty (text went to session_part instead).
	// The discriminator is the type COLUMN; anything outside user/assistant
	// (synthetic, idle, compaction, …) is conversation noise and skipped.
	// Undecodable blobs are skipped silently. Slots keep the per-session
	// message order; text that only lives in session_part fills in its slot
	// later, preserving chronology.
	slots := map[string][]transcriptSlot{}
	mrows, err := sqlDB.Query(
		`SELECT COALESCE(id, ''), COALESCE(session_id, ''), COALESCE(type, ''), COALESCE(data, '')
		 FROM session_message ORDER BY session_id, seq ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("query session_message: %w", err)
	}
	for mrows.Next() {
		var msgID, sessionID, msgType, data string
		if err := mrows.Scan(&msgID, &sessionID, &msgType, &data); err != nil {
			*droppedRows++
			continue
		}
		if _, ok := sessions[sessionID]; !ok {
			continue // orphan message (unknown session); skip silently
		}
		role := strings.ToLower(strings.TrimSpace(msgType))
		if role != "user" && role != "assistant" {
			continue
		}

		var md struct {
			Text    string        `json:"text"`
			Content []inlinePiece `json:"content"`
		}
		if err := json.Unmarshal([]byte(data), &md); err != nil {
			continue // undecodable blob; skip silently
		}
		text := md.Text
		if text == "" {
			text = joinInlinePieces(md.Content)
		} else {
			text = collapseWhitespace(text)
			if extra := joinInlinePieces(md.Content); extra != "" {
				text = strings.TrimSpace(text + " " + extra)
			}
		}
		slots[sessionID] = append(slots[sessionID], transcriptSlot{
			msgID:  msgID,
			role:   role,
			inline: text,
		})
	}
	if err := mrows.Err(); err != nil {
		mrows.Close()
		return nil, fmt.Errorf("iterate session_message rows: %w", err)
	}
	mrows.Close()

	scans := make([]opencodeScan, 0, len(order))
	for _, id := range order {
		var lines []opencodeLine
		for _, slot := range slots[id] {
			text := slot.inline
			if pt := partText[slot.msgID]; pt != "" {
				// Upstream prepends split-part text (ordinal order) to any
				// remaining inline content on the same message.
				if text == "" {
					text = pt
				} else {
					text = pt + " " + text
				}
			}
			if text == "" {
				continue
			}
			lines = append(lines, opencodeLine{Role: slot.role, Text: text})
		}
		scans = append(scans, opencodeScan{
			Session: sessions[id],
			Lines:   lines,
		})
	}
	return scans, nil
}

// loadSplitParts reads session_part when the table exists and returns the
// concatenated text of the "text"-type parts per message id (already joined
// in ordinal order). A missing table is not an error. Per-row scan failures
// bump droppedRows rather than aborting, mirroring loadScans.
//
// Memory note: every surviving part's text is materialised up front for the
// whole store. Measured comfortably within budget even for multi-year
// OpenCode histories (sub-second over ~27k parts / 471 MB); revisit with
// per-session cursors should corpora grow an order of magnitude.
func loadSplitParts(sqlDB *sql.DB, droppedRows *int) (map[string]string, error) {
	var exists int
	if err := sqlDB.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type IN ('table','view') AND name = 'session_part'",
	).Scan(&exists); err != nil {
		return nil, fmt.Errorf("inspect sqlite_master for session_part: %w", err)
	}
	out := map[string]string{}
	if exists == 0 {
		return out, nil
	}

	rows, err := sqlDB.Query(
		`SELECT COALESCE(message_id, ''), COALESCE(ordinal, 0), COALESCE(type, ''), COALESCE(data, '')
		 FROM session_part
		 ORDER BY message_id, ordinal ASC`)
	if err != nil {
		return nil, fmt.Errorf("query session_part: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var messageID, ptype, data string
		var ordinal int
		if err := rows.Scan(&messageID, &ordinal, &ptype, &data); err != nil {
			*droppedRows++
			continue
		}
		if ptype != "text" {
			continue // tool calls, files, reasoning etc. are not conversation text
		}
		var pd struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(data), &pd); err != nil {
			continue
		}
		text := collapseWhitespace(pd.Text)
		if text == "" {
			continue
		}
		if prev, ok := out[messageID]; ok {
			out[messageID] = prev + " " + text
		} else {
			out[messageID] = text
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session_part rows: %w", err)
	}
	return out, nil
}

// inlinePiece is one content[] entry inside a message data blob.
type inlinePiece struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// joinInlinePieces flattens a message's content[] pieces into one
// whitespace-collapsed line, keeping only "text" pieces.
func joinInlinePieces(content []inlinePiece) string {
	var parts []string
	for _, piece := range content {
		if piece.Type != "text" {
			continue
		}
		if t := collapseWhitespace(piece.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " ")
}

// collapseWhitespace folds all whitespace runs to single spaces and trims.
func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// buildOpencodeFactBody renders the digest stored as fact content: a one-line
// session header followed by the conversation excerpt. Returns "" when the
// session has no textual content, so callers can skip it.
func buildOpencodeFactBody(sess OpencodeSession, lines []opencodeLine) string {
	header := buildOpencodeHeader(sess)

	rendered := make([]string, 0, len(lines))
	for _, ln := range lines {
		text := truncateRunes(collapseWhitespace(ln.Text), opencodeLineMaxRunes)
		if text == "" {
			continue
		}
		rendered = append(rendered, ln.Role+": "+text)
	}
	if len(rendered) == 0 {
		return ""
	}

	full := header + "\n\n" + strings.Join(rendered, "\n")
	if utf8.RuneCountInString(full) <= opencodeDigestBudget {
		return full
	}

	return truncateTranscript(header, rendered)
}

// buildOpencodeHeader renders the session's provenance line.
func buildOpencodeHeader(sess OpencodeSession) string {
	title := sess.Title
	if title == "" {
		title = "(untitled)"
	}
	head := fmt.Sprintf("OpenCode session %q", title)
	if sess.Directory != "" {
		head += " in " + sess.Directory
	}
	if !sess.TimeCreated.IsZero() {
		head += ", started " + sess.TimeCreated.Format("2006-01-02")
	}
	if sess.Kind != kindTopLevel {
		head += " [" + sess.Kind + "]"
	}
	return head + ":"
}

// truncateTranscript keeps the head and tail of a too-long conversation.
// Roughly two thirds of the budget goes to the opening (goals, context) and
// one third to the conclusion, with an elision marker carrying the dropped
// line count. The output is deterministic for identical inputs. Contiguous
// head/tail chunks are intentionally not thinned to skip individual lines —
// the marker communicates the gap instead. Precondition: rendered is
// non-empty (callers filter empty digests before invoking).
func truncateTranscript(header string, rendered []string) string {
	if len(rendered) == 0 {
		return header
	}
	budget := opencodeDigestBudget
	headerLen := utf8.RuneCountInString(header)

	// Reserve room for the elision marker (width depends on the final count;
	// the estimate is padded and a final clamp guards any rounding excess).
	markerEstimate := len("\n... [<digits> turns elided] ...\n") + 16
	bodyBudget := budget - headerLen - markerEstimate
	if bodyBudget <= opencodeLineMaxRunes {
		// Degenerate tiny budget (e.g. an outsized user-controlled header):
		// keep just the newest single line, then clamp like every other path
		// so the budget contract always holds.
		last := rendered[len(rendered)-1]
		out := header + "\n\n… " + truncateRunes(last, budget-2)
		return clampToBudget(out, budget)
	}

	lineCost := func(s string) int { return utf8.RuneCountInString(s) + 1 /* separator */ }

	headTarget := bodyBudget * 2 / 3
	var headLines []string
	headCost := 0
	for _, ln := range rendered {
		c := lineCost(ln)
		if headCost+c > headTarget {
			break
		}
		headLines = append(headLines, ln)
		headCost += c
	}

	// tailTarget deducts the marker reserve a second time (once here, once in
	// bodyBudget): deliberate conservatism, absorbed by the final clamp.
	tailTarget := bodyBudget - headCost - markerEstimate + lineCost("")
	var tailLines []string
	tailCost := 0
	for i := len(rendered) - 1; i >= len(headLines); i-- {
		c := lineCost(rendered[i])
		if tailCost+c > tailTarget {
			break
		}
		tailLines = append([]string{rendered[i]}, tailLines...)
		tailCost += c
	}

	elided := len(rendered) - len(headLines) - len(tailLines)
	out := header + "\n\n" + strings.Join(headLines, "\n")
	if elided > 0 {
		out += fmt.Sprintf("\n... [%d turns elided] ...\n", elided)
	}
	if len(tailLines) > 0 {
		out += strings.Join(tailLines, "\n")
	}

	return clampToBudget(out, budget)
}

// clampToBudget enforces the digest budget contract: outputs exceeding the
// budget are cut at a rune boundary and finished with an ellipsis.
func clampToBudget(s string, budget int) string {
	if utf8.RuneCountInString(s) <= budget {
		return s
	}
	return string([]rune(s)[:budget-1]) + "…"
}

// truncateRunes cuts s to at most n runes without splitting a multi-byte
// character.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// ImportOpencodeDB reads every session from an OpenCode v2 SQLite database
// and stores each substantive session as one L2 semantic fact — the OpenCode
// counterpart of ImportDir/ImportAllProjects for Claude Code memory files.
// All sessions are considered, including subagent and forked ones (each is
// labelled as such in the fact header). FilesScanned counts sessions
// examined.
func (imp *Importer) ImportOpencodeDB(ctx context.Context, dbPath string) (*ImportResult, error) {
	scans, dropped, err := scanOpencodeDB(dbPath)
	if err != nil {
		return nil, err
	}

	result := &ImportResult{}
	if dropped > 0 {
		imp.logger("  warning: %d unreadable database row(s) skipped\n", dropped)
		result.Errors = append(result.Errors,
			fmt.Sprintf("%d unreadable database row(s) skipped", dropped))
	}
	for _, scan := range scans {
		result.FilesScanned++

		body := buildOpencodeFactBody(scan.Session, scan.Lines)
		if body == "" {
			imp.logger("  skipping session %s (no text content)\n", scan.Session.ID)
			continue
		}

		source := "migrated:opencode/" + scan.Session.ID
		label := fmt.Sprintf("%s [%s]", scan.Session.ID, scan.Session.Kind)
		if err := imp.insertContentFact(ctx, result, label, body, source, "", []string{"opencode"}); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("session %s: %v", scan.Session.ID, err))
		}
	}
	return result, nil
}

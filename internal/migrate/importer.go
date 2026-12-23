package migrate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/diffsec/reverie/internal/cluster"
	"github.com/diffsec/reverie/internal/embed"
	"github.com/diffsec/reverie/internal/memory"
)

// ImportResult summarizes a migration run.
type ImportResult struct {
	FilesScanned int
	FactsCreated int
	Skipped      int      // duplicate content_hash
	Errors       []string // non-fatal per-file errors
}

// merge adds the counts from another result into this one.
func (r *ImportResult) merge(other *ImportResult) {
	r.FilesScanned += other.FilesScanned
	r.FactsCreated += other.FactsCreated
	r.Skipped += other.Skipped
	r.Errors = append(r.Errors, other.Errors...)
}

// Importer reads Claude Code auto-memory markdown files and writes them
// into reverie's store as L2 semantic facts.
type Importer struct {
	store    memory.Store
	embedder embed.EmbeddingProvider
	assigner cluster.Assigner
	logger   func(string, ...any) // printf-style logger
}

// NewImporter constructs an Importer.
func NewImporter(store memory.Store, embedder embed.EmbeddingProvider, assigner cluster.Assigner, logger func(string, ...any)) *Importer {
	return &Importer{
		store:    store,
		embedder: embedder,
		assigner: assigner,
		logger:   logger,
	}
}

// ImportDir processes all .md files in a single memory directory,
// skipping MEMORY.md index files.
func (imp *Importer) ImportDir(ctx context.Context, dir string) (*ImportResult, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read directory %q: %w", dir, err)
	}

	result := &ImportResult{}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()

		// Only process .md files.
		if !strings.HasSuffix(strings.ToLower(name), ".md") {
			continue
		}

		// Skip MEMORY.md index files (case-insensitive).
		if strings.EqualFold(name, "MEMORY.md") {
			continue
		}

		result.FilesScanned++
		path := filepath.Join(dir, name)

		if err := imp.importFile(ctx, path, dir, result); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", path, err))
		}
	}

	return result, nil
}

// ImportAllProjects walks ~/.claude/projects/*/memory/ and imports
// all auto-memory files found across all projects.
func (imp *Importer) ImportAllProjects(ctx context.Context, claudeDir string) (*ImportResult, error) {
	result := &ImportResult{}

	// List project directories under claudeDir.
	entries, err := os.ReadDir(claudeDir)
	if err != nil {
		return nil, fmt.Errorf("read projects directory %q: %w", claudeDir, err)
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		memDir := filepath.Join(claudeDir, entry.Name(), "memory")
		info, err := os.Stat(memDir)
		if err != nil || !info.IsDir() {
			continue // no memory/ subdirectory; skip silently
		}

		imp.logger("scanning project %s\n", entry.Name())

		dirResult, err := imp.ImportDir(ctx, memDir)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("project %s: %v", entry.Name(), err))
			continue
		}
		result.merge(dirResult)
	}

	return result, nil
}

// importFile processes a single auto-memory .md file.
func (imp *Importer) importFile(ctx context.Context, path, dir string, result *ImportResult) error {
	parsed, err := ParseMemoryFile(path)
	if err != nil {
		return err
	}

	if parsed.Body == "" {
		imp.logger("  skipping %s (empty body)\n", filepath.Base(path))
		return nil
	}

	subtype := parsed.Type
	if subtype == "" {
		imp.logger("  warning: %s has no type field in frontmatter\n", filepath.Base(path))
	}

	label := filepath.Base(path)
	if subtype != "" {
		// Keep the taxonomy cue in the log line (mirrors the old
		// "importing <file> (<subtype>)" format) now that the shared helper
		// no longer formats subtypes itself.
		label = fmt.Sprintf("%s [%s]", label, subtype)
	}
	source := "migrated:" + filepath.Base(dir) + "/" + filepath.Base(path)
	return imp.insertContentFact(ctx, result, label, parsed.Body, source, subtype, nil)
}

// insertContentFact runs the shared ingestion pipeline: embed the content,
// assign it to a cluster, insert it as an L2 fact, and fold the outcome into
// result. label identifies the item in log lines; source becomes the fact's
// provenance tag; subtype and tags are stored verbatim ("" / nil when not
// applicable). Duplicate content (same hash) is detected by comparing the ID
// returned by InsertFact with the freshly generated one.
func (imp *Importer) insertContentFact(
	ctx context.Context,
	result *ImportResult,
	label, content, source, subtype string,
	tags []string,
) error {
	imp.logger("  importing %s\n", label)

	// Compute embedding.
	vecs, err := imp.embedder.Embed(ctx, []string{content})
	if err != nil {
		return fmt.Errorf("embed: %w", err)
	}
	vec := vecs[0]

	// Assign to a cluster.
	clusterID, isNew, err := imp.assigner.Assign(ctx, vec)
	if err != nil {
		return fmt.Errorf("cluster assign: %w", err)
	}

	// Construct the fact with a known ID so we can detect duplicates.
	factID := uuid.New().String()
	fact := memory.Fact{
		ID:         factID,
		Content:    content,
		Subtype:    subtype,
		Source:     source,
		Embedding:  vec,
		ClusterID:  clusterID,
		Confidence: 1.0,
		Tags:       tags,
	}

	returnedID, err := imp.store.InsertFact(ctx, fact)
	if err != nil {
		return fmt.Errorf("insert fact: %w", err)
	}

	if returnedID != factID {
		// InsertFact returned an existing ID — content hash already exists.
		result.Skipped++
		imp.logger("  skipped %s (duplicate)\n", label)
		return nil
	}

	result.FactsCreated++
	imp.logger("  created %s (id=%s, cluster=%s)\n", label, returnedID, clusterID)

	// Update cluster centroid if assigned to an existing cluster.
	if !isNew {
		if err := imp.assigner.AfterInsert(ctx, clusterID, vec); err != nil {
			return fmt.Errorf("after insert: %w", err)
		}
	}

	return nil
}

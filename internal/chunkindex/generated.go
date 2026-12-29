package chunkindex

import (
	"context"
	"fmt"
	"log/slog"
	"lumina/internal/embedding"
	"lumina/internal/ids"
	"lumina/internal/memorystore"
	"lumina/internal/swiftstr"
	"regexp"
	"time"

	"github.com/google/uuid"
)

// GeneratedNotes makes files the server writes itself searchable: skill outputs
// (the daily brief, job results) and memos. Each gets what an uploaded note gets,
// a memory of its own and chunks. Swift saved these files with neither, so search
// never found them.
//
// The memory's origin is memorystore.SourceSkill, which is how
// memorystore.SearchOptions.SkipGenerated keeps a brief from quoting old briefs.
type GeneratedNotes struct {
	memories *memorystore.Repository
	indexer  *Indexer
}

// generatedPathPattern is where the server writes by itself: memos and briefs, the
// reflection skills' notes, and <space>/jobs/ results. Postgres reads it too.
const generatedPathPattern = `^(memos/.+|reflections/.+|[^/]+/jobs/[^/]+)\.md$`

var generatedPath = regexp.MustCompile(generatedPathPattern)

// IsGeneratedPath reports whether the server writes files at path by itself. A user
// can put a note there too, so it is only for files whose origin is not recorded.
func IsGeneratedPath(path string) bool { return generatedPath.MatchString(path) }

// NewGeneratedNotes builds a GeneratedNotes.
func NewGeneratedNotes(memories *memorystore.Repository, indexer *Indexer) *GeneratedNotes {
	return &GeneratedNotes{memories: memories, indexer: indexer}
}

// GeneratedNote is one written file and its vault_files row.
type GeneratedNote struct {
	Tenant  uuid.UUID
	FileID  uuid.UUID
	SpaceID *uuid.UUID
	Path    string
	Content string
	// WrittenAt dates a new memory. Nil is now, right for a file just written.
	WrittenAt *time.Time
}

// Index creates or updates the file's own memory, then its chunks and links. It
// returns the number of chunks. Blank content is left alone.
func (g *GeneratedNotes) Index(ctx context.Context, n GeneratedNote) (int, error) {
	if swiftstr.TrimWhitespacesAndNewlines(n.Content) == "" {
		return 0, nil
	}
	// A provider outage still stores the memory, without a vector.
	vec, err := embedding.EmbedForWrite(ctx, g.indexer.embeddings, n.Content, n.Tenant, "generated.note")
	if err != nil {
		return 0, err
	}
	contribution := memorystore.Contribution{
		Operation: memorystore.OperationCreate, Actor: memorystore.ActorSystem, Source: memorystore.SourceSkill,
	}
	existing, err := g.memories.NoteIDByVaultFile(ctx, n.Tenant, n.FileID)
	if err != nil {
		return 0, err
	}
	var id uuid.UUID
	if existing != nil {
		id = *existing
		contribution.Operation = memorystore.OperationUpdate
		if _, err := g.memories.UpdateContent(ctx, n.Tenant, id, n.Content, vec, &contribution); err != nil {
			return 0, err
		}
	} else {
		created, err := g.memories.Create(ctx, memorystore.CreateParams{
			Tenant: n.Tenant, Content: n.Content, Embedding: vec, SourceVaultFileID: &n.FileID,
			SpaceID: n.SpaceID, ReviewState: memorystore.ReviewAuto, Contribution: &contribution,
			CreatedAt: n.WrittenAt,
		})
		if err != nil {
			return 0, err
		}
		id = created.ID
	}
	return g.indexer.Index(ctx, IndexParams{
		Tenant: n.Tenant, MemoryID: id, VaultFileID: &n.FileID, SpaceID: n.SpaceID,
		SourcePath: &n.Path, Content: n.Content,
	})
}

// IndexBestEffort is Index with failures logged and swallowed: the file is already
// saved, and the admin and MCP backfill pick up one that was missed. A nil GeneratedNotes does nothing.
func (g *GeneratedNotes) IndexBestEffort(ctx context.Context, n GeneratedNote) {
	if g == nil {
		return
	}
	if _, err := g.Index(ctx, n); err != nil {
		slog.ErrorContext(ctx, fmt.Sprintf("generated note not indexed tenant=%s path=%s: %v", ids.Upper(n.Tenant), n.Path, err))
	}
}

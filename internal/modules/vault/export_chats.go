package vault

import (
	"context"
	"lumina/internal/ids"
	"lumina/internal/modules/vault/db"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Export v2 (Go-only, 2026-12-21): the user's chats go in the archive as one
// markdown file each, so leaving Lumina takes everything with it. Only the
// user's turns and the replies are written; system prompts and tool calls stay
// out.

const (
	exportMessagePageSize = 500
	maxExportSlugBytes    = 48
)

// exportSlug is a title as a file-name part: lowercase ASCII letters and digits,
// every other run as one dash, at most 48 bytes. Nothing left is "untitled".
func exportSlug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
			continue
		}
		dash = true
	}
	slug := b.String()
	if len(slug) > maxExportSlugBytes {
		slug = strings.TrimRight(slug[:maxExportSlugBytes], "-")
	}
	if slug == "" {
		return "untitled"
	}
	return slug
}

// chatEntryName is dir/YYYY-MM-DD-slug-<first 8 hex of id>.md, the day in UTC.
// The id part keeps two chats with one title and day apart.
func chatEntryName(dir string, createdAt *time.Time, title string, id uuid.UUID) string {
	day := "0000-00-00"
	if createdAt != nil {
		day = createdAt.UTC().Format("2006-01-02")
	}
	return dir + "/" + day + "-" + exportSlug(title) + "-" + strings.ToLower(id.String()[:8]) + ".md"
}

// yamlString quotes s as JSON, which YAML reads as a double-quoted scalar, so a
// title with quotes, a newline or "---" can't break the front matter.
func yamlString(s string) string {
	var b strings.Builder
	writeSwiftJSONString(&b, s)
	return b.String()
}

// frontMatter renders key: value lines between --- fences; values come encoded.
func frontMatter(fields [][2]string) string {
	var b strings.Builder
	b.WriteString("---\n")
	for _, f := range fields {
		b.WriteString(f[0] + ": " + f[1] + "\n")
	}
	b.WriteString("---\n\n")
	return b.String()
}

func exportISO(t time.Time) string { return t.UTC().Format(swiftISO8601Seconds) }

// conversationsEntries writes conversations/ a page of chats at a time, and
// each chat a page of messages at a time, so a long history is never held whole.
func (m *Module) conversationsEntries(ctx context.Context, z *zipStream, tenant uuid.UUID, since *time.Time, exportedAt time.Time) error {
	for page := int32(0); ; page += exportMemoryPageSize {
		chats, err := m.q.ExportConversations(ctx, db.ExportConversationsParams{TenantID: tenant, Since: sinceParam(since), Offset: page, Limit: exportMemoryPageSize})
		if err != nil {
			return err
		}
		for _, c := range chats {
			if err := m.conversationEntry(ctx, z, c, exportedAt); err != nil {
				return err
			}
		}
		if len(chats) < exportMemoryPageSize {
			return nil
		}
	}
}

func (m *Module) conversationEntry(ctx context.Context, z *zipStream, c db.ExportConversationsRow, exportedAt time.Time) error {
	entry, err := z.beginEntry(chatEntryName("conversations", &c.CreatedAt, c.Title, c.ID), exportedAt)
	if err != nil {
		return err
	}
	fields := [][2]string{{"id", yamlString(ids.Upper(c.ID))}, {"title", yamlString(c.Title)}}
	if c.SpaceID != nil {
		fields = append(fields, [2]string{"space_id", yamlString(ids.Upper(*c.SpaceID))})
	}
	fields = append(fields, [2]string{"created_at", yamlString(exportISO(c.CreatedAt))}, [2]string{"exported_at", yamlString(exportISO(exportedAt))})
	if err := entry.write([]byte(frontMatter(fields))); err != nil {
		return err
	}
	for page := int32(0); ; page += exportMessagePageSize {
		msgs, err := m.q.ExportConversationMessages(ctx, db.ExportConversationMessagesParams{ConversationID: c.ID, Offset: page, Limit: exportMessagePageSize})
		if err != nil {
			return err
		}
		for _, msg := range msgs {
			if err := entry.write([]byte("### " + msg.Role + " · " + exportISO(msg.CreatedAt) + "\n\n" + msg.Content + "\n\n")); err != nil {
				return err
			}
		}
		if len(msgs) < exportMessagePageSize {
			break
		}
	}
	return entry.end()
}

// agentRoomsEntries writes agent-rooms/ the way conversationsEntries writes
// conversations/.
func (m *Module) agentRoomsEntries(ctx context.Context, z *zipStream, tenant uuid.UUID, since *time.Time, exportedAt time.Time) error {
	for page := int32(0); ; page += exportMemoryPageSize {
		rooms, err := m.q.ExportAgentRooms(ctx, db.ExportAgentRoomsParams{TenantID: tenant, Since: sinceParam(since), Offset: page, Limit: exportMemoryPageSize})
		if err != nil {
			return err
		}
		for _, r := range rooms {
			if err := m.agentRoomEntry(ctx, z, r, exportedAt); err != nil {
				return err
			}
		}
		if len(rooms) < exportMemoryPageSize {
			return nil
		}
	}
}

func (m *Module) agentRoomEntry(ctx context.Context, z *zipStream, r db.ExportAgentRoomsRow, exportedAt time.Time) error {
	entry, err := z.beginEntry(chatEntryName("agent-rooms", r.CreatedAt, r.Title, r.ID), exportedAt)
	if err != nil {
		return err
	}
	fields := [][2]string{{"id", yamlString(ids.Upper(r.ID))}, {"title", yamlString(r.Title)}}
	if r.CreatedAt != nil {
		fields = append(fields, [2]string{"created_at", yamlString(exportISO(*r.CreatedAt))})
	}
	fields = append(fields, [2]string{"exported_at", yamlString(exportISO(exportedAt))})
	if err := entry.write([]byte(frontMatter(fields))); err != nil {
		return err
	}
	for page := int32(0); ; page += exportMessagePageSize {
		msgs, err := m.q.ExportAgentRoomMessages(ctx, db.ExportAgentRoomMessagesParams{RoomID: r.ID, Offset: page, Limit: exportMessagePageSize})
		if err != nil {
			return err
		}
		for _, msg := range msgs {
			heading := "### " + roomAuthor(msg)
			if msg.CreatedAt != nil {
				heading += " · " + exportISO(*msg.CreatedAt)
			}
			if err := entry.write([]byte(heading + "\n\n" + msg.Body + "\n\n")); err != nil {
				return err
			}
		}
		if len(msgs) < exportMessagePageSize {
			break
		}
	}
	return entry.end()
}

// roomAuthor is "you" for the human, "Name (@handle)" for an agent whose member
// row is still there, and "agent" for one whose member was removed.
func roomAuthor(msg db.ExportAgentRoomMessagesRow) string {
	if msg.AuthorKind == "human" {
		return "you"
	}
	if msg.DisplayName != nil && msg.Handle != nil {
		return *msg.DisplayName + " (@" + *msg.Handle + ")"
	}
	return "agent"
}

// exportReadme is the archive's first entry: what each part is, and what an
// export leaves out.
func exportReadme(exportedAt time.Time) string {
	return "# Lumina export\n\n" +
		"export_version: 2\n" +
		"exported_at: " + exportISO(exportedAt) + "\n\n" +
		"- SOUL.md: your agent's personality file (an identity summary if you never made one).\n" +
		"- memories.json: every memory, with its kind, origin and review state.\n" +
		"- conversations/: one markdown file per chat, with your messages and the assistant's replies. System prompts and tool calls are left out.\n" +
		"- agent-rooms/: one markdown file per agent room.\n" +
		"- raw/: your vault files, as stored.\n\n" +
		"Not included: files and memories of team vaults (your chats in them are included), and files kept on the Hermes agent's own disk.\n"
}

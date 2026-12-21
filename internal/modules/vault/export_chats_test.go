package vault

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestExportSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Trip to Lisbon!":              "trip-to-lisbon",
		"":                             "untitled",
		"🙂🙂":                           "untitled",
		"Привет":                       "untitled",
		"  a -- b  ":                   "a-b",
		"Café ☕ notes":                 "caf-notes",
		strings.Repeat("a", 100):       strings.Repeat("a", 48),
		strings.Repeat("a", 47) + " b": strings.Repeat("a", 47),
	} {
		require.Equal(t, want, exportSlug(in), in)
	}
}

func TestChatEntryName(t *testing.T) {
	id := uuid.MustParse("ABCDEF12-0000-4000-8000-000000000001")
	day := time.Date(2026, 12, 21, 23, 30, 0, 0, time.FixedZone("x", -2*3600)) // 2026-12-22 in UTC
	require.Equal(t, "conversations/2026-12-22-trip-abcdef12.md", chatEntryName("conversations", &day, "Trip", id))
	require.Equal(t, "agent-rooms/0000-00-00-untitled-abcdef12.md", chatEntryName("agent-rooms", nil, "", id))
}

func TestYAMLString(t *testing.T) {
	require.Equal(t, `"a \"b\"\n---"`, yamlString("a \"b\"\n---"))
	require.Equal(t, `"café"`, yamlString("café"))
}

func TestFrontMatter(t *testing.T) {
	require.Equal(t, "---\nid: \"X\"\ntitle: \"t\"\n---\n\n", frontMatter([][2]string{{"id", `"X"`}, {"title", `"t"`}}))
}

func TestExportReadme(t *testing.T) {
	require.Equal(t, "# Lumina export\n\n"+
		"export_version: 2\n"+
		"exported_at: 2026-12-21T12:00:00Z\n\n"+
		"- SOUL.md: your agent's personality file (an identity summary if you never made one).\n"+
		"- memories.json: every memory, with its kind, origin and review state.\n"+
		"- conversations/: one markdown file per chat, with your messages and the assistant's replies. System prompts and tool calls are left out.\n"+
		"- agent-rooms/: one markdown file per agent room.\n"+
		"- raw/: your vault files, as stored.\n\n"+
		"Not included: files and memories of team vaults (your chats in them are included), and files kept on the Hermes agent's own disk.\n",
		exportReadme(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)))
}

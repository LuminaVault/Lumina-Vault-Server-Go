package teams_test

import (
	"bytes"
	"context"
	"log/slog"
	"lumina/internal/modules/teams"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The logging sender writes the invitation link only when ShowLink is set.
func TestLoggingSenderWithholdsTheLinkUnlessLocal(t *testing.T) {
	team := uuid.MustParse("7EA50000-0000-4000-8000-0000000000B1")
	send := func(cfg teams.SenderConfig) string {
		var buf bytes.Buffer
		s := teams.NewSender(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
		require.NoError(t, s.Send(context.Background(), team, "guest@example.com", "Alpha", "olga", "s3cret", time.Now()))
		return buf.String()
	}

	local := send(teams.SenderConfig{BaseURL: "https://app.example", ShowLink: true})
	require.Contains(t, local, "https://app.example/invitations/s3cret")
	require.Contains(t, local, "guest@example.com")

	deployed := send(teams.SenderConfig{BaseURL: "https://app.example"})
	require.NotContains(t, deployed, "s3cret")
	require.NotContains(t, deployed, "guest@")
	require.NotContains(t, deployed, "olga")
	require.Contains(t, deployed, "example.com")
	require.Contains(t, deployed, "7EA50000-0000-4000-8000-0000000000B1")
}

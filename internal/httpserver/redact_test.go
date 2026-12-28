package httpserver

import (
	"bytes"
	"context"
	"log/slog"
	"lumina/internal/config"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// spanRecorder keeps the spans that ended.
type spanRecorder struct{ spans []sdktrace.ReadOnlySpan }

func (r *spanRecorder) ExportSpans(_ context.Context, s []sdktrace.ReadOnlySpan) error {
	r.spans = append(r.spans, s...)
	return nil
}
func (r *spanRecorder) Shutdown(context.Context) error { return nil }

func TestLoggedPath(t *testing.T) {
	for _, tt := range []struct{ name, route, path, want string }{
		{"ordinary route keeps its path", "/v1/cards/:id", "/v1/cards/42", "/v1/cards/42"},
		{"token parameter", "/v1/team-invitations/:token/accept", "/v1/team-invitations/s3cret/accept", "/v1/team-invitations/:token/accept"},
		{"any route with a token parameter", "/v1/new/:token", "/v1/new/s3cret", "/v1/new/:token"},
		{"a longer parameter name is not a token", "/v1/x/:tokenCount", "/v1/x/3", "/v1/x/3"},
		{"no route matched", "", "/v1/team-invitations/s3cret", "/v1/team-invitations/:token"},
		{"no route matched, more segments", "", "/v1/team-invitations/s3cret/acept", "/v1/team-invitations/:token/acept"},
		{"no route matched, device token", "", "/v1/devices/s3cret", "/v1/devices/:token"},
		{"collection route", "/v1/devices", "/v1/devices", "/v1/devices"},
		{"no route matched, ordinary path", "", "/v1/nope", "/v1/nope"},
	} {
		t.Run(tt.name, func(t *testing.T) { require.Equal(t, tt.want, loggedPath(tt.route, tt.path)) })
	}
}

// A secret in the path reaches neither the request log nor the trace, whether
// the request succeeds, fails or matches no route.
func TestSecretPathSegmentsStayOutOfLogsAndTraces(t *testing.T) {
	const secret = "s3cret-invitation-token"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	spans := &spanRecorder{}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	e := New(config.Config{}, Deps{})
	e.POST("/v1/team-invitations/:token/accept", func(c *echo.Context) error {
		require.Equal(t, secret, c.Param("token"), "the handler still gets the token")
		return c.NoContent(http.StatusNoContent)
	})
	e.DELETE("/v1/devices/:token", func(*echo.Context) error { return echo.ErrInternalServerError })
	h := otelhttp.NewHandler(e, "http.server", otelhttp.WithTracerProvider(tp))

	for _, r := range []struct {
		method, path string
		code         int
	}{
		{http.MethodPost, "/v1/team-invitations/" + secret + "/accept", http.StatusNoContent},
		{http.MethodPost, "//v1/team-invitations/" + secret + "/accept/", http.StatusNoContent},
		{http.MethodGet, "/v1/team-invitations/" + secret, http.StatusNotFound},
		{http.MethodDelete, "/v1/devices/" + secret, http.StatusInternalServerError},
	} {
		logs.Reset()
		spans.spans = nil
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(r.method, r.path, http.NoBody))
		require.Equal(t, r.code, rec.Code, r.path)

		require.Contains(t, logs.String(), `"msg":"request"`)
		require.NotContains(t, logs.String(), secret)
		require.Len(t, spans.spans, 1)
		for _, a := range spans.spans[0].Attributes() {
			require.NotContains(t, a.Value.String(), secret, "span attribute %s", a.Key)
		}
		require.NotContains(t, spans.spans[0].Name(), secret)
	}
}

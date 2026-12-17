package httpapi

import (
	"log/slog"
	"testing"
)

func TestAccessLogLevel(t *testing.T) {
	for _, c := range []struct {
		status int
		route  string
		want   slog.Level
	}{
		{200, "GET /api/v1/healthz", slog.LevelDebug},
		{503, "GET /api/v1/healthz", slog.LevelError},
		{429, "GET /api/v1/healthz", slog.LevelInfo},
		{200, "GET /api/v1/items", slog.LevelInfo},
		{200, "unmatched", slog.LevelInfo},
		{500, "GET /api/v1/items", slog.LevelError},
	} {
		if got := levelFor(c.status, c.route); got != c.want {
			t.Errorf("levelFor(%d, %q) = %v, want %v", c.status, c.route, got, c.want)
		}
	}
}

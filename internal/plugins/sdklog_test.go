package plugins

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// A client's protocol mistake, which the SDK logs at error level, is logged at
// debug; the SDK's other errors stay errors.
func TestSDKLogger_AClientsMistakeIsNotAnError(t *testing.T) {
	var buf bytes.Buffer
	l := sdkLogger(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})).With("endpoint", "aggregate"))
	l.Error("method removed in the new protocol", "method", "ping")
	if buf.Len() != 0 {
		t.Errorf("hidden below info, got %s", buf.String())
	}
	l.Error("something else failed")
	if !strings.Contains(buf.String(), `"level":"ERROR"`) || !strings.Contains(buf.String(), `"endpoint":"aggregate"`) {
		t.Errorf("other errors stay errors, with their attributes: %s", buf.String())
	}

	buf.Reset()
	l = sdkLogger(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	l.Error("method removed in the new protocol", "method", "ping")
	if !strings.Contains(buf.String(), `"level":"DEBUG"`) {
		t.Errorf("at debug it is still there: %s", buf.String())
	}
}

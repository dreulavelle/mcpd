package plugins

import (
	"context"
	"log/slog"
)

// clientMistakes are messages the MCP SDK logs at error level that describe
// something a client sent wrong, not anything that failed here. The client is
// told in its own response; at error level they read as faults in this host,
// and one client pinging under the new sessionless protocol put a pair in the
// log every half hour.
var clientMistakes = map[string]bool{
	"method removed in the new protocol": true,
}

// sdkLogger is the logger handed to the SDK: the host's own, with a client's
// mistakes logged at debug, where a support call that turns debug on still
// finds them.
func sdkLogger(l *slog.Logger) *slog.Logger {
	return slog.New(demoting{l.Handler()})
}

type demoting struct{ next slog.Handler }

func (d demoting) Enabled(ctx context.Context, level slog.Level) bool {
	return d.next.Enabled(ctx, level)
}

func (d demoting) Handle(ctx context.Context, r slog.Record) error {
	if r.Level > slog.LevelDebug && clientMistakes[r.Message] {
		if !d.next.Enabled(ctx, slog.LevelDebug) {
			return nil
		}
		r.Level = slog.LevelDebug
	}
	return d.next.Handle(ctx, r)
}

func (d demoting) WithAttrs(attrs []slog.Attr) slog.Handler {
	return demoting{d.next.WithAttrs(attrs)}
}

func (d demoting) WithGroup(name string) slog.Handler {
	return demoting{d.next.WithGroup(name)}
}

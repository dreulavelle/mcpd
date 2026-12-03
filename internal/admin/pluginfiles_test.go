package admin

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spoked/mcpd/internal/auth"
	"github.com/spoked/mcpd/internal/observability"
	"github.com/spoked/mcpd/internal/plugins"
)

type filePlugin struct{}

func (filePlugin) Descriptor() plugins.Descriptor {
	return plugins.Descriptor{Name: "pbx", Version: "0.0.1", Title: "PBX"}
}
func (filePlugin) Register(_ context.Context, r *plugins.Registry) error {
	plugins.Tool(r, plugins.ToolSpec{Name: "get_thing", Title: "Thing", Description: "A thing.", Idempotent: true},
		func(context.Context, struct{}) (struct{}, error) { return struct{}{}, nil })
	return nil
}
func (filePlugin) OpenFile(_ context.Context, id string) (string, io.ReadCloser, error) {
	if id != "one" {
		return "", nil, os.ErrNotExist
	}
	return "one.csv", io.NopCloser(strings.NewReader("a,b")), nil
}

type grantVerifier struct{ p *auth.Principal }

func (grantVerifier) Scheme() string { return "test" }

func (g grantVerifier) Verify(context.Context, string, *http.Request) (*auth.Principal, error) {
	if g.p == nil {
		return nil, auth.ErrUnauthenticated
	}
	return g.p, nil
}

// A plugin's file is for whoever may call its tools, and nobody else can tell
// whether there is one.
func TestPluginFile_OnlyForThoseWhoReachThePlugin(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := plugins.NewManager(log, "test",
		func(context.Context, string, auth.Capability) error { return nil }, nil, nil, nil)
	if err := m.Register(context.Background(), filePlugin{}, "pbx", false); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		path  string
		grant string
		want  int
	}{
		"reaches it":     {"/api/plugins/pbx/files/one", "pbx", http.StatusOK},
		"does not":       {"/api/plugins/pbx/files/one", "other", http.StatusNotFound},
		"no such file":   {"/api/plugins/pbx/files/two", "pbx", http.StatusNotFound},
		"no such plugin": {"/api/plugins/none/files/one", "none", http.StatusNotFound},
	} {
		role, _ := auth.BuiltinRole(auth.RoleAdministrator)
		who := &auth.Principal{ID: "user:a", RoleID: role.ID, Permissions: role.Permissions,
			Grants: auth.GrantsAt([]string{c.grant}, auth.LevelRead), TokenID: "t"}
		s := NewServer(Options{Log: log, Verifier: grantVerifier{who}, Manager: m,
			Health: observability.NewHealthRegistry(time.Second)})
		w := request(t, s, http.MethodGet, c.path, nil)
		if w.Code != c.want {
			t.Errorf("%s: %d, want %d", name, w.Code, c.want)
		}
		if c.want == http.StatusOK && (w.Body.String() != "a,b" || w.Header().Get("Cache-Control") != "no-store") {
			t.Errorf("%s: %q %v", name, w.Body.String(), w.Header())
		}
	}
	s := NewServer(Options{Log: log, Verifier: grantVerifier{}, Manager: m,
		Health: observability.NewHealthRegistry(time.Second)})
	w := request(t, s, http.MethodGet, "/api/plugins/pbx/files/one", nil)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("signed out: %d", w.Code)
	}
}

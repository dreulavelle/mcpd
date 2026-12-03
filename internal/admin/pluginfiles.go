package admin

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"os"

	"github.com/spoked/mcpd/internal/auth"
)

// handlePluginFile downloads a file a plugin wrote, such as a call report.
//
// Who may is who may call the plugin's tools: the file is what one of them
// made. A plugin out of reach and a file that does not exist are the same
// answer, so neither can be told from the other by asking. The download is
// logged with who took it, because the file leaves this host's control.
func (s *Server) handlePluginFile(w http.ResponseWriter, r *http.Request) {
	principal := auth.FromContext(r.Context())
	name, id := r.PathValue("name"), r.PathValue("id")
	missing := func() { s.writeError(w, r, http.StatusNotFound, "there is no such file") }
	if s.opts.Manager == nil ||
		!s.opts.Authorizer.AuthorizeTool(principal, name, auth.CapRead).Allowed {
		missing()
		return
	}
	mounted := s.opts.Manager.Lookup(name)
	if mounted == nil {
		missing()
		return
	}
	files, ok := mounted.Files()
	if !ok {
		missing()
		return
	}
	filename, body, err := files.OpenFile(r.Context(), id)
	switch {
	case errors.Is(err, os.ErrNotExist):
		missing()
		return
	case err != nil:
		s.writeError(w, r, http.StatusConflict, err.Error())
		return
	}
	defer body.Close()
	s.opts.Log.WarnContext(r.Context(), "a plugin file was downloaded",
		"principal", principal.ID, "plugin", name, "file", id)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition",
		mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	if _, err := io.Copy(w, body); err != nil {
		s.opts.Log.WarnContext(r.Context(), "a plugin file download did not finish",
			"plugin", name, "file", id, "error", err)
	}
}

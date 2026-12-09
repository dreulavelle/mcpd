package app

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/spoked/mcpd/internal/config"
	"github.com/spoked/mcpd/internal/plugins"
	"github.com/spoked/mcpd/internal/settings"
)

// resolveInstanceSettings assembles what one plugin instance is configured
// with, from the three places a value can come from.
//
// In order of precedence:
//
//  1. The settings store, which is what the dashboard writes. Secrets are
//     decrypted here and handed over as values.
//  2. The configuration file's `settings:` block. A secret may be given as
//     <field>_ref, a reference resolved the way every other credential in the
//     file is, so a file still never holds one.
//  3. The field's declared default.
//
// The store winning matters: a value changed in the dashboard has to take
// precedence over the one the host started with, or the form writes to
// somewhere nothing reads. The file remains useful for provisioning a host
// that has never been opened.
//
// A plugin receives resolved values and never a reference. Where a credential
// came from is the host's problem, and asking every plugin to understand
// env:, file:, and credential: would be asking each of them to get it right.
func (a *App) resolveInstanceSettings(ctx context.Context, instance string, t plugins.Type) (map[string]any, error) {
	return a.resolveFields(ctx, instance, t.Settings)
}

// resolveFields is resolveInstanceSettings over an arbitrary field list.
//
// Split out because a remote MCP server's fields are not a compiled-in type's:
// they are derived from an imported server.json and differ per instance. The
// resolution rules are the host's either way, so there is one implementation
// and two callers rather than two implementations to keep in step.
func (a *App) resolveFields(ctx context.Context, instance string, fields []settings.Field) (map[string]any, error) {
	fileSettings := a.cfg.Plugins[instance].Settings
	resolver := config.NewSecretResolver()
	out := make(map[string]any, len(fields))

	for _, f := range fields {
		key := settings.PluginSettingKey(instance, f.Key)

		if f.Kind == settings.KindCollection {
			rows, err := a.collectionRows(ctx, instance, f, fileSettings, resolver)
			if err != nil {
				return nil, err
			}
			out[f.Key] = rows
			continue
		}

		if f.Kind == settings.KindSecret {
			if v := a.settings.Secret(ctx, key, ""); v != "" {
				out[f.Key] = v
				continue
			}
			// A file names a reference rather than carrying the value, so
			// that a config file committed to a repository leaks nothing.
			if ref, ok := stringFrom(fileSettings, f.Key+"_ref"); ok {
				v, err := resolver.Resolve(ref)
				if err != nil {
					return nil, fmt.Errorf("app: plugin %q setting %q: %w", instance, f.Key, err)
				}
				out[f.Key] = v
				continue
			}
			// A literal in the file works and is not recommended. Accepting it
			// avoids a confusing failure for someone who has not met the
			// reference syntax yet.
			if v, ok := stringFrom(fileSettings, f.Key); ok {
				out[f.Key] = v
			}
			continue
		}

		if raw, ok, err := a.settings.Get(ctx, key); err == nil && ok && raw != "" {
			out[f.Key] = decodeSetting(f.Kind, raw)
			continue
		}
		if v, ok := fileSettings[f.Key]; ok {
			out[f.Key] = v
			continue
		}
		if f.Default != nil {
			out[f.Key] = f.Default
		}
	}

	// Anything the file carries that the type did not declare is passed
	// through untouched. A plugin may accept more than it exposes for editing,
	// and silently dropping it would be worse than not offering a field.
	for k, v := range fileSettings {
		if _, taken := out[k]; taken || strings.HasSuffix(k, "_ref") {
			continue
		}
		out[k] = v
	}
	return out, nil
}

// collectionRows resolves a table setting: the rows the dashboard holds, or
// failing those the list the configuration file supplies.
//
// The store wins outright rather than merging with the file, for the same
// reason a scalar setting does: two sources that both contribute rows would
// leave nobody able to say where a customer came from or how to remove it. A
// file row may give a secret column as <column>_ref, resolved like every other
// credential in the file, so a committed file still holds none.
func (a *App) collectionRows(ctx context.Context, instance string, f settings.Field,
	fileSettings map[string]any, resolver *config.SecretResolver) ([]map[string]any, error) {
	if a.pluginRows != nil {
		stored, err := a.pluginRows.List(ctx, instance, f.Key)
		if err != nil {
			return nil, fmt.Errorf("app: plugin %q setting %q: %w", instance, f.Key, err)
		}
		if len(stored) > 0 {
			out := make([]map[string]any, 0, len(stored))
			for _, row := range stored {
				merged := make(map[string]any, len(row.Data)+len(row.Secrets))
				for k, v := range row.Data {
					merged[k] = v
				}
				for k, v := range row.Secrets {
					merged[k] = v
				}
				out = append(out, merged)
			}
			return out, nil
		}
	}

	raw, ok := fileSettings[f.Key]
	if !ok {
		return []map[string]any{}, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("app: plugin %q setting %q must be a list of rows in the configuration file", instance, f.Key)
	}
	out := make([]map[string]any, 0, len(items))
	for i, item := range items {
		row, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("app: plugin %q setting %q: row %d is not a mapping", instance, f.Key, i+1)
		}
		merged := make(map[string]any, len(row))
		for k, v := range row {
			merged[k] = v
		}
		for _, col := range f.Columns {
			if col.Kind != settings.KindSecret {
				continue
			}
			if ref, ok := stringFrom(row, col.Key+"_ref"); ok {
				v, err := resolver.Resolve(ref)
				if err != nil {
					return nil, fmt.Errorf("app: plugin %q setting %q row %d: %s: %w", instance, f.Key, i+1, col.Key, err)
				}
				merged[col.Key] = v
				delete(merged, col.Key+"_ref")
			}
		}
		out = append(out, merged)
	}
	return out, nil
}

// decodeSetting turns a stored value back into the type its field declares.
//
// Values are stored as JSON, so a string arrives quoted and a number arrives
// as a number. Decoding by declared kind rather than by inspection keeps a
// port that happens to be written "443" from reaching a plugin as a string.
func decodeSetting(kind settings.Kind, raw string) any {
	trimmed := strings.TrimSpace(raw)
	switch kind {
	case settings.KindBool:
		return trimmed == "true" || trimmed == `"true"`
	case settings.KindInt, settings.KindDuration:
		var n int
		if _, err := fmt.Sscanf(strings.Trim(trimmed, `"`), "%d", &n); err == nil {
			return n
		}
		return trimmed
	case settings.KindList:
		var list []string
		if err := unmarshalJSON(trimmed, &list); err == nil {
			return list
		}
		return splitList(trimmed)
	default:
		var s string
		if err := unmarshalJSON(trimmed, &s); err == nil {
			return s
		}
		return trimmed
	}
}

// unmarshalJSON is a named wrapper so the decode sites read as intent rather
// than as plumbing.
func unmarshalJSON(raw string, into any) error {
	return json.Unmarshal([]byte(raw), into)
}

func stringFrom(m map[string]any, key string) (string, bool) {
	raw, ok := m[key]
	if !ok {
		return "", false
	}
	s, ok := raw.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", false
	}
	return s, true
}

func splitList(raw string) []string {
	parts := strings.Split(strings.Trim(raw, `"`), ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// settingsCatalog is every setting this host has: its own, plus one group per
// configured plugin instance.
//
// Built per call rather than cached, because the answer changes when an
// instance is added or removed and a stale catalog would refuse to validate a
// field the dashboard had just drawn.
func (a *App) settingsCatalog() *settings.Catalog {
	ctx := context.Background()
	var groups []settings.Group
	for _, inst := range a.instances(ctx) {
		if inst.Runtime == plugins.RuntimeMCP {
			// A remote server's fields are not a compiled-in type's: they are
			// derived from the server.json it was imported from, and differ
			// per instance. Same group shape either way, so the settings page
			// draws both without knowing the difference.
			srv, ok := a.mcpServer(inst.Name)
			if !ok {
				continue
			}
			fields, err := a.mcpFields(srv)
			if err != nil {
				a.log.Warn("cannot render the settings for a remote MCP server",
					"server", inst.Name, "error", err)
				continue
			}
			g := settings.PluginGroup(inst.Name, srv.Parsed.DisplayTitle(), fields)
			g.Help = srv.Parsed.Description
			groups = append(groups, g)
			continue
		}
		g, ok := a.types.SettingsFor(inst.Name, inst.Type)
		if !ok {
			continue
		}
		groups = append(groups, g)
	}
	// Stable order, so the settings page does not reshuffle between requests.
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
	return settings.NewCatalog(groups...)
}

// checkPluginRow asks an instance's type whether it would start with its
// table holding row: added when id is empty, in place of that row otherwise.
// A type with no Check, or an instance this host cannot find, is not refused
// here; the rebuild after the save still reports what it finds.
func (a *App) checkPluginRow(ctx context.Context, instance, field, id string, row map[string]any) error {
	var inst *Instance
	for _, candidate := range a.instances(ctx) {
		if candidate.Name == instance {
			inst = &candidate
			break
		}
	}
	if inst == nil || inst.Runtime == plugins.RuntimeMCP || a.pluginRows == nil {
		return nil
	}
	t, ok := a.types.Lookup(inst.Type)
	if !ok || t.Check == nil {
		return nil
	}
	cfg, err := a.resolveFields(ctx, instance, t.Settings)
	if err != nil {
		return nil
	}
	stored, err := a.pluginRows.List(ctx, instance, field)
	if err != nil {
		return nil
	}
	rows := make([]map[string]any, 0, len(stored)+1)
	for _, r := range stored {
		if r.ID == id {
			rows = append(rows, row)
			continue
		}
		merged := make(map[string]any, len(r.Data)+len(r.Secrets))
		maps.Copy(merged, r.Data)
		for k, v := range r.Secrets {
			merged[k] = v
		}
		rows = append(rows, merged)
	}
	if id == "" {
		rows = append(rows, row)
	}
	cfg[field] = rows
	return t.Check(cfg)
}

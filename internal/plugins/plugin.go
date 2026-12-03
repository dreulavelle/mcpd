// Package plugins defines the host-owned contract that every integration
// implements. The interfaces live here, in the host, so that a plugin can never
// define a platform type — and so that adding an integration never requires
// editing the platform.
package plugins

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"time"
)

// namePattern constrains plugin names because a name becomes a URL path
// segment, a metrics label, a subject component, and a database value.
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

// Runtime says what kind of thing is behind a plugin.
//
// It exists because two of the host's rules are right for code this project
// ships and wrong for a third party's server reached over the network, and the
// difference has to be visible at the point the rules are applied rather than
// argued about at each call site. Everything mcpd was built with is builtin;
// only a remote MCP server is not.
type Runtime string

const (
	// RuntimeBuiltin is an integration this binary carries, in process or as
	// a subprocess speaking the sdk protocol. It is the default: a plugin that
	// says nothing is one of these.
	RuntimeBuiltin Runtime = "builtin"
	// RuntimeMCP is a remote MCP server, reached over the network and trusted
	// with nothing. It may register read tools and no mutations, its tool
	// names follow the MCP specification rather than this host's convention,
	// and one malformed tool costs that tool rather than the whole mount.
	RuntimeMCP Runtime = "mcp"
)

// Valid reports whether r is a runtime this host serves.
func (r Runtime) Valid() bool {
	switch r {
	case RuntimeBuiltin, RuntimeMCP:
		return true
	}
	return false
}

// Descriptor is a plugin's identity.
type Descriptor struct {
	// Name is the stable identifier. It forms the endpoint path
	// /mcp/<name> and prefixes every tool the plugin registers.
	Name string
	// Version is the plugin's own version, independent of the host's.
	Version string
	// Title is the human-readable label shown in clients and the dashboard.
	Title string
	// Description becomes the MCP server's instructions. Clients show it to
	// the model, so it should say what the plugin manages and what it will
	// refuse to do.
	Description string
	// Runtime says what is behind this plugin. Empty means builtin, so every
	// plugin written before remote servers existed keeps the rules it had.
	Runtime Runtime
	// Purpose is what this *instance* covers, in an operator's words -- "the
	// Springfield branch network". It is the only part of a descriptor that
	// differs between two instances of one integration, which is what it is
	// for: `observium_list_devices` served twice tells a model nothing about
	// which of two networks it is about to read.
	//
	// Empty is the ordinary state and composes to nothing. A single instance
	// of an integration is already unambiguous, and a sentence invented for it
	// would be repeated on every tool entry to say what the name said.
	//
	// Set by the host from the instance's settings, not by the plugin: it is a
	// deployment's fact, and a plugin cannot know it.
	Purpose string
}

// EffectiveRuntime resolves the zero value, which is builtin.
func (d Descriptor) EffectiveRuntime() Runtime {
	if d.Runtime == "" {
		return RuntimeBuiltin
	}
	return d.Runtime
}

// Validate checks a descriptor before registration.
func (d Descriptor) Validate() error {
	if !namePattern.MatchString(d.Name) {
		return fmt.Errorf("plugins: name %q must match %s", d.Name, namePattern)
	}
	if !d.EffectiveRuntime().Valid() {
		return fmt.Errorf("plugins: plugin %s declares unknown runtime %q", d.Name, d.Runtime)
	}
	if d.Version == "" {
		return fmt.Errorf("plugins: plugin %s requires a version", d.Name)
	}
	if d.Title == "" {
		return fmt.Errorf("plugins: plugin %s requires a title", d.Name)
	}
	return nil
}

// Endpoint returns the HTTP path this plugin is served at.
func (d Descriptor) Endpoint() string { return "/mcp/" + d.Name }

// Plugin is the minimum contract. A plugin exposing only read tools implements
// exactly these two methods.
//
// Lifecycle is deliberately absent: most plugins have no background work, and
// requiring them to implement empty Start and Shutdown methods would be noise.
// Plugins that do need lifecycle implement the optional interfaces below and
// the host discovers them by type assertion.
type Plugin interface {
	// Descriptor returns the plugin's identity. It must be constant.
	Descriptor() Descriptor

	// Register declares the plugin's tools and mutations. It is called once,
	// during startup, before the endpoint accepts traffic. It must not start
	// goroutines or dial upstream systems; use Starter for that.
	Register(ctx context.Context, r *Registry) error
}

// Starter is implemented by plugins with background work or upstream
// connections to establish.
type Starter interface {
	// Start is called after Register and before the endpoint opens. A plugin
	// marked required in configuration fails host startup if Start errors;
	// otherwise the plugin is marked unhealthy and the host continues.
	Start(ctx context.Context) error
}

// Stopper is implemented by plugins needing orderly teardown. Shutdown is
// called with a bounded context during host shutdown, in reverse registration
// order.
type Stopper interface {
	Shutdown(ctx context.Context) error
}

// FileSource is implemented by a plugin that writes files for a person to
// download: too large for a tool result, and not for a model to read. The host
// serves them to anybody who may read the plugin. An id that names nothing is
// os.ErrNotExist. The caller closes what it is given.
type FileSource interface {
	OpenFile(ctx context.Context, id string) (name string, body io.ReadCloser, err error)
}

// Checker is implemented by plugins that can report on their upstream
// dependency. A plugin without it is assumed healthy once started.
type Checker interface {
	Check(ctx context.Context) Health
}

// HealthReporter is implemented by a plugin that already knows how it is,
// without going and finding out.
//
// Check asks a plugin to establish its state now, which may mean a round trip.
// This asks for the state it last observed, which costs nothing. The two are
// separate because there are places -- startup being the one that matters --
// where the host needs an answer and a plugin has just produced one: a remote
// MCP server's Start deliberately does not fail when its upstream is down, so
// it records what it found and returns. Calling Check there would dial the
// same unreachable address a second time, serially, for every such plugin.
type HealthReporter interface {
	Health() Health
}

// HealthState is a plugin's readiness.
type HealthState string

const (
	// HealthyState means the plugin and its upstream are fully operational.
	HealthyState HealthState = "healthy"
	// DegradedState means the plugin is serving but impaired — for example
	// reads work while the upstream write API is unreachable.
	DegradedState HealthState = "degraded"
	// UnhealthyState means the plugin cannot serve.
	UnhealthyState HealthState = "unhealthy"
)

// Health is a plugin's self-report.
type Health struct {
	State HealthState `json:"state"`
	// Message is surfaced on the readiness endpoint and in the dashboard, so
	// it must never contain credentials, tokens, or full upstream URLs with
	// embedded secrets.
	Message string `json:"message,omitempty"`
	// CheckedAt records when the report was produced.
	CheckedAt time.Time `json:"checked_at"`
}

// Healthy returns a healthy report.
func Healthy() Health {
	return Health{State: HealthyState, CheckedAt: time.Now()}
}

// Degraded returns a degraded report.
func Degraded(msg string) Health {
	return Health{State: DegradedState, Message: msg, CheckedAt: time.Now()}
}

// Unhealthy returns an unhealthy report.
func Unhealthy(msg string) Health {
	return Health{State: UnhealthyState, Message: msg, CheckedAt: time.Now()}
}

// Store is a small namespaced key-value store backed by the host database. It
// is for plugin bookkeeping — a sync cursor, a cached upstream identifier — not
// for domain data, and not for anything that needs to be transactional with an
// operation.
type Store interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string) error
}

// Publisher emits plugin-domain events. The host binds the
// mcp.plugin.<name>. prefix, so a plugin cannot publish outside its own
// namespace or forge another plugin's events.
type Publisher interface {
	// Publish queues an event under the plugin's namespace. subject is the
	// suffix, e.g. "ap.offline" becomes "mcp.plugin.cnmaestro.ap.offline".
	Publish(ctx context.Context, subject string, payload any) error
}

// SecretSource resolves a named secret. Secrets are fetched at the point of
// use and never stored in configuration structs, so that a config dump cannot
// leak a credential.
type SecretSource interface {
	// Secret returns the value for a name declared in configuration. The
	// returned value must not be logged or included in error messages.
	Secret(name string) (string, error)
}

// CacheObserver records what a plugin's own read cache did.
//
// Narrow deliberately. A plugin that could reach the whole metrics surface
// could invent series the host then has to carry, and an integration's own
// domain data is exactly the thing that does not belong in a metric -- see the
// test in docs/architecture.md for what belongs in this host at all. Reporting
// a cache hit is not domain data; it is this host's own behaviour, and the
// question it answers is whether a cache is earning its memory.
//
// kind is a class of read, never an identifier: a label carrying a device
// address is a new time series per device.
type CacheObserver interface {
	CacheEvent(plugin, kind, event string)
}

// What a plugin's read cache did with one call.
const (
	// CacheHit was answered from memory.
	CacheHit = "hit"
	// CacheMiss went upstream.
	CacheMiss = "miss"
	// CacheShared joined a fetch already in flight rather than starting a
	// second one. Counted separately because it is the half of the win a hit
	// rate does not show.
	CacheShared = "shared"
)

// Deps is what a plugin receives at construction.
//
// Note what is deliberately absent: no operations service, no audit service,
// no database handle. A plugin that cannot reach operation state cannot
// corrupt it, which makes the guarantee structural rather than a convention
// that reviewers have to enforce.
type Deps struct {
	// Instance is the name this plugin is configured under, which is not
	// necessarily its type: two instances of one integration differ only by
	// this. It is what the endpoint, the tool prefix, and every operation
	// record are keyed on.
	Instance string
	// Log is pre-tagged with the plugin name.
	Log *slog.Logger
	// Store is namespaced to this plugin.
	Store Store
	// Events is namespaced to this plugin.
	Events Publisher
	// Secrets resolves credentials declared in this plugin's config.
	Secrets SecretSource
	// HTTP is a client with bounded connections, sane timeouts, and a
	// transport that redacts credentials from error messages.
	HTTP *http.Client
	// Now is injectable so plugins can be tested deterministically.
	Now func() time.Time
	// Scratch is a directory on disk a plugin may spool a large download to.
	// It is shared, so a plugin names its own files and removes them; empty
	// means the operating system's temporary directory, which in the
	// container is a small tmpfs and therefore memory.
	Scratch string
	// Cache records what a plugin's own read cache did. Nil is allowed and is
	// what a host with no metrics endpoint supplies.
	Cache CacheObserver
	// Upstream records how long one request to this plugin's own API took, so
	// a slow answer can be attributed to the far end rather than to this host.
	// Nil is allowed.
	Upstream UpstreamObserver
}

// UpstreamObserver records one round trip a plugin made to its own API.
//
// As narrow as CacheObserver and for the same reason. outcome is two words --
// whether the request worked -- rather than a status code, because the
// question a latency histogram answers is "was this slow", and a label per
// status multiplies the series for no gain.
type UpstreamObserver interface {
	UpstreamRequest(plugin, outcome string, d time.Duration)
}

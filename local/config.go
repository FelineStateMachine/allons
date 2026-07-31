package local

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/sync"
	"github.com/FelineStateMachine/allons/local/transport"
)

// Config is everything an application declares about itself. Every field
// except AppID and Schema has a working default, so the smallest credible
// application sets four of them (DESIGN.md §3.1).
type Config struct {
	// AppID is a reverse-DNS identifier, e.g. "dev.example.notes". It names
	// the data directory and derives the ALPN, so two applications never
	// share a sync namespace.
	AppID string

	// ALPN overrides the derived protocol identifier. Default: AppID+"/sync/1".
	ALPN string

	// DataDir overrides the storage location.
	// Default: os.UserConfigDir()/AppID.
	DataDir string

	// Schema is the generated descriptor from gen/registry.go.
	Schema Schema

	// Assets is the embedded static file tree served under /static/.
	Assets fs.FS

	// Logger receives framework logs. Default: JSON to logs/app.jsonl plus
	// text to stderr in dev.
	Logger *slog.Logger

	// Routes builds the application's handler. It is a factory rather than a
	// prebuilt http.Handler because handlers need the *App —
	// CreateWorkspace, JoinWorkspace, and SetActive all live on it. Open
	// constructs the App, then calls this once.
	Routes func(*App) http.Handler

	// Bootstrap decides what happens on first launch, when no workspace
	// exists yet. Default: AutoWorkspace("Personal").
	Bootstrap Bootstrap

	// Limits bounds frame sizes, upload sizes, and abuse budgets. The zero
	// value means safe defaults (DESIGN.md §16.1).
	Limits Limits

	// EffectPolicy bounds how hard the outbox retries. The zero value means
	// DefaultEffectPolicy. The registry itself lives on Schema, because it is
	// generated; only the retry budget is an application's to tune.
	EffectPolicy EffectPolicy

	// Sync configures the replication engine: the relay to fall back to, how
	// often anti-entropy runs, and whether Start brings the network up at all
	// (DESIGN.md §3.1). The zero value replicates with the documented defaults.
	Sync SyncConfig

	// Policy decides which actor may emit which kind, for local commands and
	// inbound remote operations alike (DESIGN.md §3.3: "Authors override
	// per-kind or per-workspace by supplying their own Policy"). Nil means
	// auth.DefaultPolicy, which auth.Authorize substitutes itself, so there is
	// no defaulting step here that could disagree with it.
	//
	// An implementation must be a pure function of (actor, op, membership
	// snapshot at op.HLC). It is consulted on the apply path and again by
	// §9.4's re-evaluation pass over operations already applied, so one that
	// consulted a clock or a connection would give a different answer on the
	// replay than it gave the first time — and the two together are how a
	// workspace diverges from itself.
	//
	// **It is not consulted yet.** local/emit.go's tx.authorize passes
	// auth.DefaultPolicy{} literally, and changing that line belongs to the
	// unit that owns that file. Setting this today changes no decision, and
	// saying so here is better than a field that looks wired.
	Policy auth.Policy

	// Clock overrides the wall-clock source. Tests and the simulator inject
	// a virtual clock here; nothing else should set it.
	Clock func() time.Time
}

// Limits are the local, non-replicated bounds. Anything here may only *delay*
// or *bound resource use* — never cause an operation to be rejected or
// quarantined, because a rejection that differs between replicas is a
// partition by configuration (DESIGN.md §16.1a). Rejection thresholds live in
// replicated WorkspaceLimits instead.
type Limits struct {
	MaxFrame            int           // 1 MiB
	MaxOpsPerBatch      int           // 256
	MaxOpPayload        int           // 256 KiB
	MaxBlobSize         int64         // 2 GiB
	MaxBlobChunk        int           // 256 KiB
	MaxWantSpan         uint64        // 10_000
	MaxPeerSessions     int           // 32
	MaxStreamsPerPeer   int           // 6
	MaxInflightOps      int           // 1024
	MaxFormBytes        int64         // 8 MiB — request body ceiling for web.Bind
	MaxUploadBytes      int64         // 64 MiB — per-file ceiling for web.File
	HandshakeTimeout    time.Duration // 10s
	StreamIdleTimeout   time.Duration // 60s
	SessionTimeout      time.Duration // 30m without progress
	MaxClockSkewWarn    time.Duration // 5m
	MaxClockDriftReject time.Duration // 24h
	StrikeLimit         int           // 3 per session
	MaxDecompressRatio  int           // 100
	PeerBytesPerHour    int64         // 256 MiB
	EagerBlobMax        int64         // 1 MiB
	MaxQuarantineBytes  int64         // 1 GiB
	ShutdownTimeout     time.Duration // 10s — hard deadline for App.Close
}

// DefaultLimits are the shipped defaults. They are set far above observed use
// — roughly 100x a heavy user's p99 — so an honest member never encounters one.
func DefaultLimits() Limits {
	return Limits{
		MaxFrame:            1 << 20,
		MaxOpsPerBatch:      256,
		MaxOpPayload:        256 << 10,
		MaxBlobSize:         2 << 30,
		MaxBlobChunk:        256 << 10,
		MaxWantSpan:         10_000,
		MaxPeerSessions:     32,
		MaxStreamsPerPeer:   6,
		MaxInflightOps:      1024,
		MaxFormBytes:        8 << 20,
		MaxUploadBytes:      64 << 20,
		HandshakeTimeout:    10 * time.Second,
		StreamIdleTimeout:   60 * time.Second,
		SessionTimeout:      30 * time.Minute,
		MaxClockSkewWarn:    5 * time.Minute,
		MaxClockDriftReject: 24 * time.Hour,
		StrikeLimit:         3,
		MaxDecompressRatio:  100,
		PeerBytesPerHour:    256 << 20,
		EagerBlobMax:        1 << 20,
		MaxQuarantineBytes:  1 << 30,
		ShutdownTimeout:     10 * time.Second,
	}
}

// withDefaults fills every zero field from DefaultLimits. Callers get the
// documented default for anything they did not set, rather than a zero that
// would mean "reject everything".
func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxFrame == 0 {
		l.MaxFrame = d.MaxFrame
	}
	if l.MaxOpsPerBatch == 0 {
		l.MaxOpsPerBatch = d.MaxOpsPerBatch
	}
	if l.MaxOpPayload == 0 {
		l.MaxOpPayload = d.MaxOpPayload
	}
	if l.MaxBlobSize == 0 {
		l.MaxBlobSize = d.MaxBlobSize
	}
	if l.MaxBlobChunk == 0 {
		l.MaxBlobChunk = d.MaxBlobChunk
	}
	if l.MaxWantSpan == 0 {
		l.MaxWantSpan = d.MaxWantSpan
	}
	if l.MaxPeerSessions == 0 {
		l.MaxPeerSessions = d.MaxPeerSessions
	}
	if l.MaxStreamsPerPeer == 0 {
		l.MaxStreamsPerPeer = d.MaxStreamsPerPeer
	}
	if l.MaxInflightOps == 0 {
		l.MaxInflightOps = d.MaxInflightOps
	}
	if l.MaxFormBytes == 0 {
		l.MaxFormBytes = d.MaxFormBytes
	}
	if l.MaxUploadBytes == 0 {
		l.MaxUploadBytes = d.MaxUploadBytes
	}
	if l.HandshakeTimeout == 0 {
		l.HandshakeTimeout = d.HandshakeTimeout
	}
	if l.StreamIdleTimeout == 0 {
		l.StreamIdleTimeout = d.StreamIdleTimeout
	}
	if l.SessionTimeout == 0 {
		l.SessionTimeout = d.SessionTimeout
	}
	if l.MaxClockSkewWarn == 0 {
		l.MaxClockSkewWarn = d.MaxClockSkewWarn
	}
	if l.MaxClockDriftReject == 0 {
		l.MaxClockDriftReject = d.MaxClockDriftReject
	}
	if l.StrikeLimit == 0 {
		l.StrikeLimit = d.StrikeLimit
	}
	if l.MaxDecompressRatio == 0 {
		l.MaxDecompressRatio = d.MaxDecompressRatio
	}
	if l.PeerBytesPerHour == 0 {
		l.PeerBytesPerHour = d.PeerBytesPerHour
	}
	if l.EagerBlobMax == 0 {
		l.EagerBlobMax = d.EagerBlobMax
	}
	if l.MaxQuarantineBytes == 0 {
		l.MaxQuarantineBytes = d.MaxQuarantineBytes
	}
	if l.ShutdownTimeout == 0 {
		l.ShutdownTimeout = d.ShutdownTimeout
	}
	return l
}

// SyncConfig configures replication (DESIGN.md §3.1: "relay config,
// anti-entropy interval, autostart").
//
// Every zero value here means *the documented default*, never "off" — the same
// convention sync.Options keeps, and for the same reason: a field somebody
// forgot must not silently remove the correctness backstop. That is why
// Autostart is a three-valued type rather than a bool. A bool's zero value would
// make "I did not configure sync" mean "never replicate", and an application
// shipped that way looks like a convergence bug for as long as it takes somebody
// to think of looking at the config.
type SyncConfig struct {
	// Autostart decides whether App.Start binds the endpoint and starts an
	// engine for every open workspace. Zero is AutostartDefault, which is on.
	Autostart Autostart

	// AntiEntropyInterval is how often a live session re-exchanges heads. Zero
	// means sync.DefaultAntiEntropyInterval — 30s, jittered (DESIGN.md §8.3).
	//
	// It is the one timing knob worth exposing, because it is the *only* thing
	// that bounds convergence latency when every push is lost: shortening it
	// costs a small frame per peer per interval and lengthening it is how a
	// battery-conscious build trades latency for radio.
	AntiEntropyInterval time.Duration

	// RelayURL replaces the relay set with a single relay. Empty keeps whatever
	// the transport's preset configures.
	RelayURL string

	// DisableRelay removes relays entirely, so a direct path is the only path.
	// This is how an application says "this machine must not talk to anyone
	// else's infrastructure", and how a test asserts it measured hole punching
	// rather than a relay round trip.
	DisableRelay bool

	// BindAddr is the local UDP address to bind, in host:port form. Empty means
	// the transport's default: all interfaces, ephemeral port.
	//
	// It constrains one socket rather than the endpoint — "127.0.0.1:0" still
	// binds an IPv6 socket on all interfaces (docs/gate-b.md §4.7) — so it is
	// not what makes anything hermetic. DisableRelay is.
	BindAddr string

	// Endpoint overrides how the transport is created. Nil means the built-in
	// iroh endpoint, keyed by keys/endpoint.key (DESIGN.md §9.1).
	//
	// It is the seam the simulator arrives through: localtest supplies a
	// deterministic transport.Transport, which is what lets two whole
	// local.Apps converge in one process with no CGO, no network, and no iroh
	// (DESIGN.md §2). Nothing but a test and the harness should set it — like
	// Clock, it is a documented injection point and not a feature.
	//
	// The App closes whatever this returns during its own shutdown, in
	// DESIGN.md §16.4's order.
	Endpoint func(ctx context.Context) (transport.Transport, error)
}

// Autostart is whether App.Start brings replication up. It is three-valued so
// that the zero value can mean "the documented default" instead of "off"; see
// SyncConfig.
type Autostart int

const (
	// AutostartDefault is the zero value, and means AutostartOn.
	AutostartDefault Autostart = iota
	// AutostartOn makes App.Start bind the endpoint and start an engine per
	// open workspace, which is DESIGN.md §3.1's "Start starts endpoint +
	// accept loop".
	AutostartOn
	// AutostartOff leaves the network alone: Start binds nothing and starts no
	// engine, which is what `--offline` and most tests want. Workspace.Sync
	// still returns a working engine, and starting it binds the endpoint then —
	// so "off" means "not until you ask", never "not available".
	AutostartOff
)

// on reports whether App.Start should bring replication up.
func (a Autostart) on() bool { return a != AutostartOff }

// DefaultSyncConfig is the shipped configuration: replication on, anti-entropy
// at DESIGN.md §8.3's interval, and whatever relays the transport's preset
// chooses.
func DefaultSyncConfig() SyncConfig {
	return SyncConfig{
		Autostart:           AutostartOn,
		AntiEntropyInterval: sync.DefaultAntiEntropyInterval,
	}
}

// withDefaults fills every zero field from DefaultSyncConfig.
func (s SyncConfig) withDefaults() SyncConfig {
	d := DefaultSyncConfig()
	if s.Autostart == AutostartDefault {
		s.Autostart = d.Autostart
	}
	if s.AntiEntropyInterval <= 0 {
		s.AntiEntropyInterval = d.AntiEntropyInterval
	}
	return s
}

// ── first launch ────────────────────────────────────────────────────────────

// Bootstrap decides what happens on first launch, when no workspace exists and
// a route that requires one cannot serve the screen that creates one
// (DESIGN.md §11.1).
type Bootstrap interface {
	// bootstrap runs once during Open, after the store is ready. Returning a
	// non-nil WorkspaceID makes that workspace active.
	bootstrap(*App) (WorkspaceID, error)
	// welcomePath is where RequireWorkspace redirects when nothing is active.
	welcomePath() string
}

type autoWorkspace struct{ name string }

// AutoWorkspace creates and activates a workspace with the given name on first
// launch. This is the default, and it costs the application nothing: the
// ten-minute path is `new` → `dev` → edit a model and a handler, with no
// workspace code at all.
func AutoWorkspace(name string) Bootstrap { return autoWorkspace{name: name} }

func (a autoWorkspace) welcomePath() string { return "/" }

type builtinWelcome struct{}

// BuiltinWelcome serves framework-owned create and join screens at
// /_allons/welcome, styled by the application's own CSS.
func BuiltinWelcome() Bootstrap { return builtinWelcome{} }

func (builtinWelcome) bootstrap(*App) (WorkspaceID, error) { return WorkspaceID{}, nil }
func (builtinWelcome) welcomePath() string                 { return "/_allons/welcome" }

type customBootstrap struct{ path string }

// CustomBootstrap hands the first-launch experience to the application. The
// path is where RequireWorkspace redirects; the application owns that route.
func CustomBootstrap(welcomePath string) Bootstrap { return customBootstrap{path: welcomePath} }

func (customBootstrap) bootstrap(*App) (WorkspaceID, error) { return WorkspaceID{}, nil }
func (c customBootstrap) welcomePath() string               { return c.path }

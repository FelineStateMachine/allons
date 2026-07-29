package local

import (
	"io/fs"
	"log/slog"
	"net/http"
	"time"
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

	// Sync configures the replication engine. Not yet used at v0.0.x, which
	// has no networking at all.
	Sync SyncConfig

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

// SyncConfig configures replication. At v0.0.x there is no networking, so the
// only field that has an effect is Autostart, which is false throughout.
type SyncConfig struct {
	Autostart           bool
	AntiEntropyInterval time.Duration // 30s, jittered
	RelayURL            string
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

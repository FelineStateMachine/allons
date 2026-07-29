package local

// Framework change topics. Every one of these is always present, whatever the
// application's schema contains, so the bridge JS can subscribe unconditionally
// and a fragment can depend on them existing (DESIGN.md §3.5).
const (
	// TopicSyncStatus fires when the replication picture changes: a peer
	// connects, a head advances, an ack lands.
	TopicSyncStatus = "local:sync-status"
	// TopicPeerChanged fires when a peer's session state machine moves.
	TopicPeerChanged = "local:peer-changed"
	// TopicWorkspaceChanged fires when the active workspace changes, and is
	// what re-points the event bridge's workspace filter.
	TopicWorkspaceChanged = "local:workspace-changed"
	// TopicConflict fires when a merge records an unresolved conflict.
	TopicConflict = "local:conflict"
	// TopicBlobProgress fires as an attachment transfer advances, so a
	// placeholder image can retry.
	TopicBlobProgress = "local:blob-progress"
	// TopicUpgradeRequired fires when a peer's schema version is ahead of
	// ours and its operations are being quarantined rather than reduced.
	TopicUpgradeRequired = "local:upgrade-required"
)

// FrameworkTopics is the complete set, in the order the bridge subscribes.
var FrameworkTopics = []string{
	TopicSyncStatus,
	TopicPeerChanged,
	TopicWorkspaceChanged,
	TopicConflict,
	TopicBlobProgress,
	TopicUpgradeRequired,
}

// TopicFor returns the conventional change topic for a model table, which is
// what the generator emits unless a +allons:model directive overrides it.
func TopicFor(table string) string { return "local:" + table + "-changed" }

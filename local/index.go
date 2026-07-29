package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// The workspace index answers "which workspaces does this device belong to,
// and which one is active" without opening a single database.
//
// The alternative — scanning workspaces/ and opening each database to read its
// name — would defeat the lazy-open property that keeps startup cost
// proportional to what the user is looking at rather than to how many
// workspaces they belong to (DESIGN.md §3.1). It is a cache of replicated
// state, never a source of truth: every field here is recoverable from the
// workspace databases themselves, which is what makes losing it survivable.
type workspaceIndex struct {
	mu    sync.RWMutex
	path  string
	state indexState
}

type indexState struct {
	Workspaces []indexEntry `json:"workspaces"`
	Active     string       `json:"active,omitempty"`
}

type indexEntry struct {
	ID        WorkspaceID `json:"id"`
	Name      string      `json:"name"`
	CreatedAt int64       `json:"created_at"`
}

func loadIndex(path string) (*workspaceIndex, error) {
	idx := &workspaceIndex{path: path}

	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return idx, nil
	case err != nil:
		return nil, fmt.Errorf("local: read workspace index %s: %w", path, err)
	}

	if err := json.Unmarshal(data, &idx.state); err != nil {
		// A corrupt index is recoverable — rebuild it by scanning the
		// directory — but doing so silently would hide a real disk problem, so
		// the caller decides.
		return nil, fmt.Errorf("local: workspace index %s is corrupt: %w", path, err)
	}
	return idx, nil
}

// rebuildIndex reconstructs the index from the workspace directory tree. It is
// what recovers from a corrupt or deleted index, and it is why the index can
// be a cache rather than a source of truth.
func rebuildIndex(path, workspacesDir string) (*workspaceIndex, error) {
	idx := &workspaceIndex{path: path}

	entries, err := os.ReadDir(workspacesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return idx, nil
	}
	if err != nil {
		return nil, fmt.Errorf("local: scan %s: %w", workspacesDir, err)
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id, err := ParseWorkspaceID(e.Name())
		if err != nil {
			continue // not a workspace directory
		}
		info, err := e.Info()
		var created int64
		if err == nil {
			created = info.ModTime().UnixMilli()
		}
		// The name lives in the workspace's own `workspaces` table; leaving it
		// empty here rather than opening every database keeps the rebuild
		// cheap, and the name is refilled the first time each one is opened.
		idx.state.Workspaces = append(idx.state.Workspaces, indexEntry{ID: id, CreatedAt: created})
	}
	idx.sortLocked()
	return idx, idx.saveLocked()
}

func (i *workspaceIndex) list() []indexEntry {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return append([]indexEntry(nil), i.state.Workspaces...)
}

func (i *workspaceIndex) has(id WorkspaceID) bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	for _, e := range i.state.Workspaces {
		if e.ID == id {
			return true
		}
	}
	return false
}

func (i *workspaceIndex) activeID() (WorkspaceID, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.state.Active == "" {
		return WorkspaceID{}, false
	}
	id, err := ParseWorkspaceID(i.state.Active)
	if err != nil {
		return WorkspaceID{}, false
	}
	return id, true
}

func (i *workspaceIndex) add(e indexEntry) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	for n, existing := range i.state.Workspaces {
		if existing.ID == e.ID {
			i.state.Workspaces[n] = e
			return i.saveLocked()
		}
	}
	i.state.Workspaces = append(i.state.Workspaces, e)
	i.sortLocked()
	return i.saveLocked()
}

func (i *workspaceIndex) remove(id WorkspaceID) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	out := i.state.Workspaces[:0]
	for _, e := range i.state.Workspaces {
		if e.ID != id {
			out = append(out, e)
		}
	}
	i.state.Workspaces = out
	if i.state.Active == id.String() {
		i.state.Active = ""
	}
	return i.saveLocked()
}

func (i *workspaceIndex) setActive(id WorkspaceID) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.state.Active = id.String()
	return i.saveLocked()
}

// sortLocked keeps the file's contents a deterministic function of its
// membership, so a diff of the index shows a real change rather than map
// iteration order.
func (i *workspaceIndex) sortLocked() {
	sort.Slice(i.state.Workspaces, func(a, b int) bool {
		if i.state.Workspaces[a].CreatedAt != i.state.Workspaces[b].CreatedAt {
			return i.state.Workspaces[a].CreatedAt < i.state.Workspaces[b].CreatedAt
		}
		return i.state.Workspaces[a].ID.String() < i.state.Workspaces[b].ID.String()
	})
}

func (i *workspaceIndex) saveLocked() error {
	data, err := json.MarshalIndent(i.state, "", "  ")
	if err != nil {
		return fmt.Errorf("local: encode workspace index: %w", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(i.path), 0o700); err != nil {
		return fmt.Errorf("local: create index directory: %w", err)
	}
	if err := writeFileAtomic(i.path, data, 0o600); err != nil {
		return fmt.Errorf("local: write workspace index %s: %w", i.path, err)
	}
	return nil
}

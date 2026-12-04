package management

// Phi's fork: the management handler implements keypolicy.KeyList, so the key
// lifecycle routes under /v0/management/key-policies change access.api-keys
// through the same lock and writer as the v0 /api-keys routes.

import (
	"context"
	"fmt"
	"slices"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// APIKeys returns a copy of the current client keys.
func (h *Handler) APIKeys() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.cfg.APIKeys)
}

// WithAPIKeys runs fn with the current client keys under h.mu, the lock every
// key-list change holds, so a policy write in fn can't interleave with one.
func (h *Handler) WithAPIKeys(fn func(keys []string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn(slices.Clone(h.cfg.APIKeys))
}

// ChangeAPIKeys runs change under h.mu, saves the returned list in the v0
// layout and applies the reload before it returns, so the caller can report
// the new key list as active. On an error nothing is saved.
func (h *Handler) ChangeAPIKeys(ctx context.Context, change func(keys []string) ([]string, error)) ([]string, error) {
	h.mu.Lock()
	previous := slices.Clone(h.cfg.APIKeys)
	next, err := change(slices.Clone(previous))
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	h.cfg.APIKeys = slices.Clone(next)
	if errSave := config.SaveConfigPreserveComments(h.configFilePath, h.cfg, false); errSave != nil {
		h.cfg.APIKeys = previous
		h.mu.Unlock()
		return nil, fmt.Errorf("save config: %w", errSave)
	}
	snapshot := h.reloadSnapshotConfigLocked()
	h.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	h.reloadConfigAfterManagementSave(context.WithoutCancel(ctx), snapshot)
	return slices.Clone(next), nil
}

package agent

import (
	"context"
	"fmt"
	"time"
)

func normalizeEngineV02(cfg *EngineConfig) error {
	l := &cfg.Limits
	if l.MaxHistoryBytes < 0 || l.MaxTreeHistoryBytes < 0 || l.MaxRequestBytes < 0 || l.MaxStateBytes < 0 || l.MaxArtifactReadBytes < 0 {
		return fmt.Errorf("negative runtime byte limit")
	}
	if l.MaxHistoryBytes == 0 {
		l.MaxHistoryBytes = 4 * 1024 * 1024
	}
	if l.MaxTreeHistoryBytes == 0 {
		l.MaxTreeHistoryBytes = 16 * 1024 * 1024
	}
	if l.MaxRequestBytes == 0 {
		l.MaxRequestBytes = 2 * 1024 * 1024
	}
	if l.MaxStateBytes == 0 {
		l.MaxStateBytes = 64 * 1024 * 1024
	}
	if l.MaxArtifactReadBytes == 0 {
		l.MaxArtifactReadBytes = 65536
	}
	caps := map[string]ModelCapabilities{}
	for k, v := range cfg.ModelCapabilities {
		if k == "" || v.ContextWindowTokens < 0 || v.MaxOutputTokens < 0 {
			return fmt.Errorf("invalid model capacity registration")
		}
		caps[k] = v
	}
	cfg.ModelCapabilities = caps
	if cfg.TokenEstimator == nil {
		cfg.TokenEstimator = ByteTokenEstimator{}
	}
	return nil
}
func (e *Engine) closeTrees(ctx context.Context) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closing = true
	ownedIDs := map[RunID]bool{}
	for id := range e.controllers {
		ownedIDs[id] = true
	}
	e.mu.Unlock()
	if err := e.cfg.Store.Update(ctx, func(st *State) error {
		for id, r := range st.Runs {
			owned := ownedIDs[id]
			if !r.State.Terminal() && (owned && (r.State == Running || r.State == Cancelling) || r.State == Created || r.State == Waiting) {
				for target, node := range st.Runs {
					if descendant(*st, target, id) && !node.State.Terminal() {
						st.StopIntents[target] = "cancel"
					}
				}
			}
		}
		return checkStateBytes(*st, e.cfg.Limits)
	}); err != nil {
		return err
	}
	e.notifyScheduler()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := e.schedule(); err != nil {
			return err
		}
		e.mu.Lock()
		active := len(e.controllers)
		e.mu.Unlock()
		if active == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	e.schedulerStopOnce.Do(func() { close(e.schedulerStop) })
	select {
	case <-e.schedulerDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	if err := e.cfg.Store.Close(); err != nil {
		return err
	}
	e.closed = true
	engineStoreOwners.Lock()
	delete(engineStoreOwners.stores, e.cfg.Store)
	engineStoreOwners.Unlock()
	return nil
}

package server

import (
	"encoding/json"
	"log/slog"
	"os"
	"time"
)

// serviceDenyState is the persisted view of one service's deny source: the
// last good document's rules as the app sent them, recompiled at boot.
type serviceDenyState struct {
	Rules     []DenyRule `json:"rules"`
	ETag      string     `json:"etag,omitempty"`
	FetchedAt time.Time  `json:"fetched_at"`
	// Source records which endpoint the rules came from, so a redeploy with a
	// different source drops the ETag instead of offering it to an endpoint
	// that never issued it.
	Source string `json:"source,omitempty"`
}

// dynamicDenyState is the on-disk schema of dynamic-deny.state.
type dynamicDenyState struct {
	Services map[string]*serviceDenyState `json:"services"`
	SavedAt  time.Time                    `json:"saved_at"`
}

// loadState restores the last good documents, so a restart refuses what it
// refused before without the app being up.
func (dm *DynamicDenyManager) loadState() {
	if dm.config.StatePath == "" {
		return
	}

	data, err := os.ReadFile(dm.config.StatePath)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Error("Failed to read dynamic deny state; polled deny rules apply after the first poll", "path", dm.config.StatePath, "error", err)
		}
		return
	}

	var state dynamicDenyState
	if err := json.Unmarshal(data, &state); err != nil {
		slog.Error("Failed to parse dynamic deny state; polled deny rules apply after the first poll", "path", dm.config.StatePath, "error", err)
		return
	}

	dm.mu.Lock()
	for name, serviceState := range state.Services {
		// Guard against hand-edited or partially written files.
		if serviceState == nil {
			slog.Warn("Skipping invalid dynamic deny state entry", "service", name)
			continue
		}
		dm.states[name] = serviceState
	}
	dm.mu.Unlock()

	slog.Info("Restored dynamic deny state", "path", dm.config.StatePath, "services", len(state.Services))
}

// saveState persists the last good documents atomically. Writers are
// serialized: concurrent polls share one temp file path.
func (dm *DynamicDenyManager) saveState() {
	if dm.config.StatePath == "" {
		return
	}

	dm.saveLock.Lock()
	defer dm.saveLock.Unlock()

	dm.mu.Lock()
	services := make(map[string]*serviceDenyState, len(dm.states))
	for name, state := range dm.states {
		services[name] = state
	}
	dm.mu.Unlock()

	data, err := json.Marshal(dynamicDenyState{Services: services, SavedAt: time.Now()})
	if err != nil {
		slog.Warn("Failed to marshal dynamic deny state", "error", err)
		return
	}

	if err := writeFileAtomic(dm.config.StatePath, data, 0600); err != nil {
		slog.Warn("Failed to save dynamic deny state", "path", dm.config.StatePath, "error", err)
	}
}

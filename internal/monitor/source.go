package monitor

import (
	"fmt"
	"sync"
)

// ActiveSession represents a discovered active agent session.
type ActiveSession struct {
	Key      string // unique key for offset tracking
	WindowID string // tmux window ID
}

// TranscriptSource defines the interface for pluggable transcript sources.
// Each source knows how to discover sessions, read new entries, and detect
// UI state for a specific agent runtime (Claude Code, OpenCode, etc.).
type TranscriptSource interface {
	// Name returns the source's identifier (e.g. "claude", "opencode").
	Name() string

	// DiscoverSessions returns all currently active sessions for this source.
	DiscoverSessions() []ActiveSession

	// ReadNewEntries reads new transcript entries from a session starting at the given offset.
	// Returns parsed entries, the new offset, and any error.
	ReadNewEntries(session ActiveSession, lastOffset int64) ([]ParsedEntry, int64, error)

	// ExtractStatusLine detects the agent's status from terminal output.
	// Returns the status text and whether a status was found.
	ExtractStatusLine(paneText string) (string, bool)

	// IsInteractiveUI returns true if the pane text contains an interactive UI prompt.
	IsInteractiveUI(paneText string) bool
}

var (
	sourceMu sync.RWMutex
	sources  = make(map[string]TranscriptSource)
)

// ProfiledSource is implemented by sources whose runner has a known TUI
// profile (e.g. pi). Sources without it fall back to ClaudeProfile, the
// historical default.
type ProfiledSource interface {
	MonitorProfile() MonitorProfile
}

// WindowProfiledSource picks a profile per window. VM sources need this:
// one VMSource serves every guest runner, so the pane's profile must come
// from that agent's mirror format, not from a source-wide default.
type WindowProfiledSource interface {
	MonitorProfileForWindow(windowID string) MonitorProfile
}

// ProfileForWindow resolves the TUI profile for a source/window pair.
// Window-specific selection wins, then a source-wide profile, then the
// Claude default kept for pre-profile sources/tests.
func ProfileForWindow(src TranscriptSource, windowID string) MonitorProfile {
	if ws, ok := src.(WindowProfiledSource); ok {
		return ws.MonitorProfileForWindow(windowID)
	}
	if ps, ok := src.(ProfiledSource); ok {
		return ps.MonitorProfile()
	}
	return ClaudeProfile()
}

// IsInteractiveUIForWindow and ExtractStatusLineForWindow keep source-specific
// pane heuristics (OpenCode's Build bar, bridge's empty profile) while giving
// window-profiled sources (the VM source) the right per-window profile.
// Sources that only implement ProfiledSource keep their own methods: PiSource
// already routes through PiProfile.
func IsInteractiveUIForWindow(src TranscriptSource, windowID, paneText string) bool {
	if ws, ok := src.(WindowProfiledSource); ok {
		return IsInteractiveUIFor(paneText, ws.MonitorProfileForWindow(windowID))
	}
	return src.IsInteractiveUI(paneText)
}

func ExtractStatusLineForWindow(src TranscriptSource, windowID, paneText string) (string, bool) {
	if ws, ok := src.(WindowProfiledSource); ok {
		return ExtractStatusLineFor(paneText, ws.MonitorProfileForWindow(windowID))
	}
	return src.ExtractStatusLine(paneText)
}

// ExtractInteractiveContentForWindow picks the extraction profile for a
// source/window pair. Interactive UI extraction has no source-specific
// methods today, so ProfileForWindow covers both VM mirrors and pi.
func ExtractInteractiveContentForWindow(src TranscriptSource, windowID, paneText string) (UIContent, bool) {
	return ExtractInteractiveContentFor(paneText, ProfileForWindow(src, windowID))
}

// RegisterSource adds a TranscriptSource to the global registry.
func RegisterSource(name string, src TranscriptSource) {
	sourceMu.Lock()
	defer sourceMu.Unlock()
	sources[name] = src
}

// GetSource returns a registered TranscriptSource by name.
func GetSource(name string) (TranscriptSource, error) {
	sourceMu.RLock()
	defer sourceMu.RUnlock()
	src, ok := sources[name]
	if !ok {
		return nil, fmt.Errorf("unknown transcript source: %q", name)
	}
	return src, nil
}

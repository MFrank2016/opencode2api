package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"opencode2api/internal/config"
)

const (
	exitStateVersion     = 1
	maxExitStateEntries  = 4096
	exitStateFileSuffix  = ".exits.json"
	exitStateTempPattern = ".exits-*.tmp"
	// exitStateSaveInterval coalesces bursts of exit cool-downs into one
	// rewrite. The state is only an optimization cache, so losing the last
	// second on a crash is acceptable while avoiding a full rewrite + fsync on
	// every exhausted exit.
	exitStateSaveInterval = time.Second
)

type exitStateEntry struct {
	BlockedUntil   time.Time `json:"blocked_until,omitempty"`
	FreeLimitUntil time.Time `json:"free_limit_until,omitempty"`
}

type exitStateFile struct {
	Version int                       `json:"version"`
	Exits   map[string]exitStateEntry `json:"exits"`
}

type exitStateStore struct {
	path     string
	logger   *slog.Logger
	mu       sync.Mutex
	exits    map[string]exitStateEntry
	lastSave time.Time
	saveAt   *time.Timer
	dirty    bool
}

func newExitStateStore(path string, logger *slog.Logger) *exitStateStore {
	store := &exitStateStore{path: path, logger: logger, exits: make(map[string]exitStateEntry)}
	if path == "" {
		return store
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return store
	}
	if err != nil {
		store.warn("anonymous exit state ignored", "path", path, "error", err)
		return store
	}
	var file exitStateFile
	if err := json.Unmarshal(data, &file); err != nil || file.Version != exitStateVersion {
		if err == nil {
			err = os.ErrInvalid
		}
		store.warn("anonymous exit state ignored", "path", path, "error", err)
		return store
	}
	if file.Exits != nil {
		store.exits = file.Exits
	}
	store.pruneLocked(time.Now())
	return store
}

func (s *exitStateStore) warn(msg string, args ...any) {
	if s != nil && s.logger != nil {
		s.logger.Warn(msg, append([]any{"component", "gateway", "event", "anonymous_exit_state"}, args...)...)
	}
}

func (s *exitStateStore) entry(key string) exitStateEntry {
	if s == nil || key == "" {
		return exitStateEntry{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.pruneLocked(now)
	entry := s.exits[key]
	if !entry.BlockedUntil.After(now) {
		entry.BlockedUntil = time.Time{}
	}
	if !entry.FreeLimitUntil.After(now) {
		entry.FreeLimitUntil = time.Time{}
	}
	return entry
}

func (s *exitStateStore) record(key string, blockedUntil, freeLimitUntil time.Time) {
	if s == nil || key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.pruneLocked(now)
	entry := s.exits[key]
	if blockedUntil.After(entry.BlockedUntil) {
		entry.BlockedUntil = blockedUntil
	}
	if freeLimitUntil.After(entry.FreeLimitUntil) {
		entry.FreeLimitUntil = freeLimitUntil
	}
	if !entry.BlockedUntil.After(now) && !entry.FreeLimitUntil.After(now) {
		delete(s.exits, key)
		return
	}
	if entry.BlockedUntil.Before(now) {
		entry.BlockedUntil = time.Time{}
	}
	if entry.FreeLimitUntil.Before(now) {
		entry.FreeLimitUntil = time.Time{}
	}
	s.exits[key] = entry
	s.trimLocked()
	s.persistLocked()
}

// persistLocked saves immediately when the last save is older than the
// coalescing window, otherwise marks the store dirty and lets one timer flush
// the accumulated changes.
func (s *exitStateStore) persistLocked() {
	if s.path == "" {
		return
	}
	if s.lastSave.IsZero() || time.Since(s.lastSave) >= exitStateSaveInterval {
		s.flushLocked()
		return
	}
	s.dirty = true
	if s.saveAt == nil {
		s.saveAt = time.AfterFunc(exitStateSaveInterval, s.flush)
	}
}

func (s *exitStateStore) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveAt = nil
	if !s.dirty {
		return
	}
	s.flushLocked()
}

func (s *exitStateStore) flushLocked() {
	s.dirty = false
	s.lastSave = time.Now()
	if err := s.saveLocked(); err != nil {
		s.warn("anonymous exit state save failed", "path", s.path, "error", err)
	}
}

func (s *exitStateStore) pruneLocked(now time.Time) {
	for key, entry := range s.exits {
		if !entry.BlockedUntil.After(now) {
			entry.BlockedUntil = time.Time{}
		}
		if !entry.FreeLimitUntil.After(now) {
			entry.FreeLimitUntil = time.Time{}
		}
		if entry.BlockedUntil.IsZero() && entry.FreeLimitUntil.IsZero() {
			delete(s.exits, key)
			continue
		}
		s.exits[key] = entry
	}
}

func (s *exitStateStore) trimLocked() {
	if len(s.exits) <= maxExitStateEntries {
		return
	}
	keys := make([]string, 0, len(s.exits))
	for key := range s.exits {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := s.exits[keys[i]], s.exits[keys[j]]
		return entryExpiry(a).Before(entryExpiry(b))
	})
	for _, key := range keys[:len(keys)-maxExitStateEntries] {
		delete(s.exits, key)
	}
}

func entryExpiry(entry exitStateEntry) time.Time {
	switch {
	case entry.BlockedUntil.IsZero():
		return entry.FreeLimitUntil
	case entry.FreeLimitUntil.IsZero():
		return entry.BlockedUntil
	case entry.BlockedUntil.Before(entry.FreeLimitUntil):
		return entry.BlockedUntil
	default:
		return entry.FreeLimitUntil
	}
}

func (s *exitStateStore) saveLocked() error {
	if s == nil || s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(exitStateFile{Version: exitStateVersion, Exits: s.exits}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, exitStateTempPattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func exitStateKey(proxy *proxyTransport) string {
	if proxy == nil {
		return ""
	}
	raw := strings.TrimSpace(proxy.name)
	if network := config.DirectNetwork(raw); network != "" {
		return raw
	}
	clean, _ := config.ParseProxyEntry(raw)
	if network := config.DirectNetwork(clean); network != "" {
		return clean
	}
	canonical := clean
	if u, err := url.Parse(clean); err == nil && u.Host != "" {
		if u.User != nil {
			username := u.User.Username()
			if username == "" {
				u.User = nil
			} else {
				u.User = url.User(username)
			}
		}
		u.RawQuery = ""
		u.ForceQuery = false
		u.Fragment = ""
		canonical = u.String()
	} else {
		canonical = config.RedactURL(raw)
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func (g *Gateway) attachExitState(store *exitStateStore) {
	if g == nil || g.transports == nil || store == nil {
		return
	}
	now := time.Now()
	for _, proxy := range g.transports.items {
		if proxy == nil {
			continue
		}
		proxy.exitState = store
		entry := store.entry(exitStateKey(proxy))
		if entry.BlockedUntil.After(now) {
			until := entry.BlockedUntil.UnixNano()
			if until > proxy.blockedUntil.Load() {
				proxy.blockedUntil.Store(until)
			}
		}
		if entry.FreeLimitUntil.After(now) {
			until := entry.FreeLimitUntil.UnixNano()
			if until > proxy.freeLimitUntil.Load() {
				proxy.freeLimitUntil.Store(until)
			}
		}
	}
}

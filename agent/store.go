package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Store keeps on disk what must survive an agent restart:
// each device's baseline, quarantines and the audit log.
type Store struct {
	dir string
	mu  sync.Mutex

	remote    bool             // audit goes to the platform (queued until confirmed)
	pending   []map[string]any // queued events, not yet confirmed
	recent    []map[string]any // latest events, for the local dashboard
	auditBoot int64            // agent start time: prefix of the event ids
	auditSeq  int64
}

type Baseline struct {
	Serial    string   `json:"serial"`
	Packages  []string `json:"packages"`
	CreatedAt string   `json:"createdAt"`
}

func NewStore(dir string) (*Store, error) {
	for _, sub := range []string{"baselines", "quarantine"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	return &Store{dir: dir, auditBoot: time.Now().UnixNano()}, nil
}

func safe(serial string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r == '.' {
			return '_'
		}
		return r
	}, serial)
}

func (s *Store) baselinePath(serial string) string {
	return filepath.Join(s.dir, "baselines", safe(serial)+".json")
}

func (s *Store) HasBaseline(serial string) bool {
	_, err := os.Stat(s.baselinePath(serial))
	return err == nil
}

func (s *Store) LoadBaseline(serial string) (*Baseline, error) {
	b, err := os.ReadFile(s.baselinePath(serial))
	if err != nil {
		return nil, err
	}
	var bl Baseline
	return &bl, json.Unmarshal(b, &bl)
}

func (s *Store) SaveBaseline(bl Baseline) error {
	b, _ := json.MarshalIndent(bl, "", "  ")
	return os.WriteFile(s.baselinePath(bl.Serial), b, 0o644)
}

func (s *Store) quarantinePath(serial string) string {
	return filepath.Join(s.dir, "quarantine", safe(serial))
}

// Quarantined returns the quarantine reason, or "" if the device is cleared.
func (s *Store) Quarantined(serial string) string {
	b, err := os.ReadFile(s.quarantinePath(serial))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (s *Store) SetQuarantine(serial, reason string) error {
	if reason == "" {
		err := os.Remove(s.quarantinePath(serial))
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return os.WriteFile(s.quarantinePath(serial), []byte(reason), 0o644)
}

// Audit. Without a platform (lab), events go to audit.log. With a platform (P0.7), they go to an
// on-disk queue (audit-outbox.jsonl) only until the platform confirms receipt: the record lives on
// Cloudflare, not on the host's computer. Recent events are also kept in memory for the local
// dashboard.

const auditRing = 2000

func (s *Store) auditPath() string  { return filepath.Join(s.dir, "audit.log") }
func (s *Store) outboxPath() string { return filepath.Join(s.dir, "audit-outbox.jsonl") }

// Audit records an event. Each event has a unique id, so the platform can ignore duplicates.
func (s *Store) Audit(event, serial string, data map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auditSeq++
	rec := map[string]any{"at": time.Now().Format(time.RFC3339), "event": event, "serial": serial,
		"id": fmt.Sprintf("%x-%d", s.auditBoot, s.auditSeq)}
	for k, v := range data {
		rec[k] = v
	}
	s.recent = append(s.recent, rec)
	if len(s.recent) > auditRing {
		s.recent = s.recent[len(s.recent)-auditRing:]
	}
	path := s.auditPath()
	if s.remote {
		path = s.outboxPath()
		s.pending = append(s.pending, rec)
	}
	appendJSONLine(path, rec)
}

func appendJSONLine(path string, rec map[string]any) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(rec)
	f.Write(append(b, '\n'))
}

func readJSONLines(path string) []map[string]any {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}

// EnableRemoteAudit turns on sending to the platform: loads the leftover queue and moves the old
// audit.log into it (events without an id get one derived from the content, stable across attempts).
func (s *Store) EnableRemoteAudit() (queued int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remote = true
	s.pending = readJSONLines(s.outboxPath())
	if legacy := readJSONLines(s.auditPath()); len(legacy) > 0 {
		for _, ev := range legacy {
			if _, ok := ev["id"].(string); !ok {
				b, _ := json.Marshal(ev)
				sum := sha256.Sum256(b)
				ev["id"] = "legado-" + hex.EncodeToString(sum[:8])
			}
			appendJSONLine(s.outboxPath(), ev)
		}
		s.pending = append(s.pending, legacy...)
		s.recent = append(legacy, s.recent...)
		if len(s.recent) > auditRing {
			s.recent = s.recent[len(s.recent)-auditRing:]
		}
		os.Remove(s.auditPath())
	}
	return len(s.pending)
}

// PendingAudit returns up to max events not yet confirmed by the platform.
func (s *Store) PendingAudit(max int) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := min(max, len(s.pending))
	return append([]map[string]any(nil), s.pending[:n]...)
}

// AckAudit removes from the queue the events the platform stored and rewrites the file.
func (s *Store) AckAudit(ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	acked := make(map[string]bool, len(ids))
	for _, id := range ids {
		acked[id] = true
	}
	kept := s.pending[:0]
	for _, ev := range s.pending {
		if id, _ := ev["id"].(string); !acked[id] {
			kept = append(kept, ev)
		}
	}
	s.pending = kept
	if len(kept) == 0 {
		os.Remove(s.outboxPath())
		return
	}
	tmp := s.outboxPath() + ".tmp"
	os.Remove(tmp)
	for _, ev := range kept {
		appendJSONLine(tmp, ev)
	}
	os.Rename(tmp, s.outboxPath())
}

// ReadAudit returns a device's latest events, oldest first. With session, only that session's
// events.
func (s *Store) ReadAudit(serial, session string, limit int) ([]map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []map[string]any
	if s.remote {
		all = s.recent
	} else {
		all = readJSONLines(s.auditPath())
	}
	out := []map[string]any{}
	for _, ev := range all {
		if ev["serial"] != serial || session != "" && ev["session"] != session {
			continue
		}
		out = append(out, ev)
		if len(out) > limit {
			out = out[1:]
		}
	}
	return out, nil
}

/* ---------- host policy ---------- */

func (s *Store) jsonPath(sub, serial string) string {
	os.MkdirAll(filepath.Join(s.dir, sub), 0o755)
	return filepath.Join(s.dir, sub, safe(serial)+".json")
}

// LoadPolicy returns nil if the device has no policy (the fleet's own device).
func (s *Store) LoadPolicy(serial string) (*HostPolicy, error) {
	b, err := os.ReadFile(s.jsonPath("policies", serial))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p HostPolicy
	return &p, json.Unmarshal(b, &p)
}

func (s *Store) SavePolicy(serial string, p *HostPolicy) error {
	path := s.jsonPath("policies", serial)
	if p == nil {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, _ := json.MarshalIndent(p, "", "  ")
	return os.WriteFile(path, b, 0o644)
}

/* ---------- debug mode ---------- */

type debugMark struct {
	Serial string `json:"serial"`
	Since  string `json:"since"`
}

// LoadDebug returns the devices in debug mode (state/debug/<serial>.json).
func (s *Store) LoadDebug() map[string]bool { return s.loadMarks("debug") }

func (s *Store) SaveDebug(serial string, on bool) error { return s.saveMark("debug", serial, on) }

// LoadDedicated returns the dedicated devices (state/dedicated/<serial>.json): phones of the fleet's
// own hub whose session runs on the main display (see Registry.SetDedicated).
func (s *Store) LoadDedicated() map[string]bool { return s.loadMarks("dedicated") }

func (s *Store) SaveDedicated(serial string, on bool) error {
	return s.saveMark("dedicated", serial, on)
}

// loadMarks reads the per-device on/off marks kept in state/<dir>/<serial>.json.
func (s *Store) loadMarks(dir string) map[string]bool {
	out := map[string]bool{}
	files, _ := filepath.Glob(filepath.Join(s.dir, dir, "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var m debugMark
		if json.Unmarshal(b, &m) == nil && m.Serial != "" {
			out[m.Serial] = true
		}
	}
	return out
}

func (s *Store) saveMark(dir, serial string, on bool) error {
	path := s.jsonPath(dir, serial)
	if !on {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, _ := json.MarshalIndent(debugMark{Serial: serial, Since: time.Now().Format(time.RFC3339)}, "", "  ")
	return os.WriteFile(path, b, 0o644)
}

// Restricted: apps the policy suspended in the current session (to undo even after a crash).
func (s *Store) LoadRestricted(serial string) ([]string, error) {
	b, err := os.ReadFile(s.jsonPath("restricted", serial))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pkgs []string
	return pkgs, json.Unmarshal(b, &pkgs)
}

func (s *Store) SaveRestricted(serial string, pkgs []string) error {
	path := s.jsonPath("restricted", serial)
	if len(pkgs) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, _ := json.Marshal(pkgs)
	return os.WriteFile(path, b, 0o644)
}

// ActiveSession: id of the session open on the device, written to disk on open and deleted only
// when the cleanup finishes. If the agent restarts or the device disappears, whoever finds the
// marker cleans up.
func (s *Store) ActiveSession(serial string) string {
	b, err := os.ReadFile(filepath.Join(s.dir, "active", safe(serial)))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (s *Store) SetActiveSession(serial, id string) error {
	path := filepath.Join(s.dir, "active", safe(serial))
	if id == "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	os.MkdirAll(filepath.Join(s.dir, "active"), 0o755)
	return os.WriteFile(path, []byte(id), 0o644)
}

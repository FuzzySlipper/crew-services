// Package hookspool delivers crew mail to a runtime that has no inbox another
// process can post into, and that nothing outside can start a turn in, but
// that runs Claude Code style hooks inside a session which may add context to
// it: ZCode (crew-zcode) and Codex Desktop on Windows (crew-codex's hooks
// mode). The dshdriver's delivery machinery runs over a spool: each delivery
// is written to the session's folder under the driver's directory, and the
// session's own hooks hand it in.
//
//   - UserPromptSubmit hands in everything waiting, at the start of a turn.
//   - PostToolUse hands in next_step and no_wake mail at a tool boundary
//     inside a running turn.
//   - Stop hands in next_turn and next_step mail once a turn ends, by asking
//     the runtime to continue. no_wake mail never goes this way, since that
//     would start work.
//
// A session is registered by its SessionStart (or first UserPromptSubmit)
// hook, which writes sessions/<id>.json and asks the driver for its address.
package hookspool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"crew-services/internal/dshdriver"
)

// Kinds of spooled mail, from the sender's activation policy.
const (
	KindNextTurn = "next_turn"
	KindNextStep = "next_step"
	KindNoWake   = "no_wake"
)

// SessionRecord is what a session's hooks record about it.
type SessionRecord struct {
	SessionID string    `json:"session_id"`
	Cwd       string    `json:"cwd"`
	Model     string    `json:"model,omitempty"`
	AgentType string    `json:"agent_type,omitempty"`
	StartedAt time.Time `json:"started_at"`
	SeenAt    time.Time `json:"seen_at"`
}

// Spooled is one delivery waiting for a session's hooks.
type Spooled struct {
	RequestID string    `json:"request_id"`
	Kind      string    `json:"kind"`
	Text      string    `json:"text"`
	At        time.Time `json:"at"`
	file      string
}

// Spool is one user's sessions of a runtime seen as a dshdriver.Native.
type Spool struct {
	// Dir is the driver's directory (~/.crew-zcode, ~/.crew-codex), shared
	// with the hooks.
	Dir string
	// Runtime names the runtime in errors ("ZCode").
	Runtime string
	// Keep is how long a session that ran no hook stays listed.
	Keep time.Duration
	now  func() time.Time

	mu sync.Mutex
	// held is every request spooled for a session.
	held map[string]map[string]time.Time
}

// New reads the record of spooled requests from dir.
func New(dir, runtime string, keep time.Duration, now func() time.Time) (*Spool, error) {
	z := &Spool{Dir: dir, Runtime: runtime, Keep: keep, now: now, held: map[string]map[string]time.Time{}}
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		return nil, err
	}
	if err := z.load(); err != nil {
		return nil, err
	}
	return z, nil
}

var sessionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// ValidSession reports whether id can name a session's files.
func ValidSession(id string) bool { return sessionName.MatchString(id) }

func (z *Spool) notFound(id string) error {
	return &dshdriver.RemoteError{Method: "session", Code: "session/not-found", Message: "no " + z.Runtime + " session " + id}
}

// Session reads one session's record.
func (z *Spool) Session(id string) (SessionRecord, bool) {
	if !ValidSession(id) {
		return SessionRecord{}, false
	}
	data, err := os.ReadFile(filepath.Join(z.Dir, "sessions", id+".json"))
	if err != nil {
		return SessionRecord{}, false
	}
	var r SessionRecord
	if json.Unmarshal(data, &r) != nil || r.SessionID != id {
		return SessionRecord{}, false
	}
	return r, true
}

// Sessions lists the sessions whose hooks ran within Keep, newest first.
func (z *Spool) Sessions() []SessionRecord {
	entries, _ := os.ReadDir(filepath.Join(z.Dir, "sessions"))
	cutoff := z.now().Add(-z.Keep)
	var out []SessionRecord
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		if r, ok := z.Session(id); ok && r.SeenAt.After(cutoff) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SeenAt.After(out[j].SeenAt) })
	return out
}

// List reports every recent session as available and busy. "Busy" lets the
// fabric hand over every policy at any time; the hooks still hand each in as
// its sender asked (see the package comment). Reported idle, the fabric would
// hold no_wake mail back, and it would block the mail behind it.
func (z *Spool) List(context.Context) ([]dshdriver.SessionSummary, error) {
	var out []dshdriver.SessionSummary
	for _, r := range z.Sessions() {
		out = append(out, dshdriver.SessionSummary{SessionID: r.SessionID, AgentAvailable: true, Running: true, Cwd: r.Cwd, UpdatedAt: r.SeenAt.UnixMilli()})
	}
	return out, nil
}

// State lists the requests spooled for the session as its queue, which is how
// the driver checks that a delivery arrived.
func (z *Spool) State(_ context.Context, id string) (dshdriver.SessionState, error) {
	if _, ok := z.Session(id); !ok {
		return dshdriver.SessionState{}, z.notFound(id)
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	state := dshdriver.SessionState{Active: true, Running: true}
	for rid := range z.held[id] {
		state.Queue = append(state.Queue, dshdriver.QueuedItem{ID: rid, RPCID: rid})
	}
	return state, nil
}

// Events reports the session's model, as its SessionStart hook gave it.
func (z *Spool) Events(_ context.Context, id string, _ int) ([]dshdriver.Event, error) {
	r, ok := z.Session(id)
	if !ok {
		return nil, z.notFound(id)
	}
	if r.Model == "" {
		return nil, nil
	}
	data, _ := json.Marshal(map[string]any{"message": map[string]any{"source": map[string]any{"model": Model(r.Model)}}})
	return []dshdriver.Event{{Type: "assistant/message", Data: data}}, nil
}

// Model is the model name from a "provider/model" (ZCode's form); a bare
// model name is kept as it is.
func Model(m string) string {
	if _, model, ok := strings.Cut(m, "/"); ok && model != "" {
		return model
	}
	return m
}

// Prompt spools next_turn ("queue") and next_step ("steer") mail.
func (z *Spool) Prompt(_ context.Context, p dshdriver.PromptRequest) error {
	kind := KindNextTurn
	if p.Mode == "steer" {
		kind = KindNextStep
	}
	return z.spool(p, kind)
}

// Inject spools no_wake mail, which only a hook inside a turn hands in.
func (z *Spool) Inject(_ context.Context, p dshdriver.PromptRequest) error {
	return z.spool(p, KindNoWake)
}

func (z *Spool) spool(p dshdriver.PromptRequest, kind string) error {
	if _, ok := z.Session(p.SessionID); !ok {
		return z.notFound(p.SessionID)
	}
	z.mu.Lock()
	_, done := z.held[p.SessionID][p.RequestID]
	z.mu.Unlock()
	if done {
		return nil
	}
	dir := filepath.Join(z.Dir, "pending", p.SessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	at := z.now().UTC()
	name := fmt.Sprintf("%020d-%s.json", at.UnixNano(), safeName(p.RequestID))
	data, _ := json.Marshal(Spooled{RequestID: p.RequestID, Kind: kind, Text: p.Text, At: at})
	tmp := filepath.Join(dir, "."+name)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	return z.markHeld(p.SessionID, p.RequestID)
}

func safeName(s string) string {
	return regexp.MustCompile(`[^A-Za-z0-9_-]+`).ReplaceAllString(s, "_")
}

type heldRecord struct {
	Session   string    `json:"session"`
	RequestID string    `json:"request_id"`
	At        time.Time `json:"at"`
}

// heldFor is how long a spooled request is remembered.
const heldFor = 14 * 24 * time.Hour

func (z *Spool) markHeld(session, requestID string) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	if _, ok := z.held[session][requestID]; ok {
		return nil
	}
	at := z.now().UTC()
	if z.held[session] == nil {
		z.held[session] = map[string]time.Time{}
	}
	z.held[session][requestID] = at
	f, err := os.OpenFile(filepath.Join(z.Dir, "held.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	line, _ := json.Marshal(heldRecord{Session: session, RequestID: requestID, At: at})
	_, err = f.Write(append(line, '\n'))
	return err
}

func (z *Spool) load() error {
	data, err := os.ReadFile(filepath.Join(z.Dir, "held.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	cutoff := z.now().Add(-heldFor)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		var r heldRecord
		if json.Unmarshal(scanner.Bytes(), &r) != nil || r.At.Before(cutoff) {
			continue
		}
		if z.held[r.Session] == nil {
			z.held[r.Session] = map[string]time.Time{}
		}
		z.held[r.Session][r.RequestID] = r.At
	}
	return scanner.Err()
}

// Record writes or refreshes a session's record from a hook. It keeps the
// first start time, and the model and agent type it already had when the hook
// gave none.
func Record(dir string, r SessionRecord, now time.Time) error {
	if !ValidSession(r.SessionID) {
		return fmt.Errorf("bad session id %q", r.SessionID)
	}
	path := filepath.Join(dir, "sessions", r.SessionID+".json")
	if data, err := os.ReadFile(path); err == nil {
		var old SessionRecord
		if json.Unmarshal(data, &old) == nil {
			if !old.StartedAt.IsZero() {
				r.StartedAt = old.StartedAt
			}
			if r.Model == "" {
				r.Model = old.Model
			}
			if r.AgentType == "" {
				r.AgentType = old.AgentType
			}
			if r.Cwd == "" {
				r.Cwd = old.Cwd
			}
		}
	}
	if r.StartedAt.IsZero() {
		r.StartedAt = now.UTC()
	}
	r.SeenAt = now.UTC()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(r)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Take moves the session's waiting mail of the given kinds to taken/ and
// returns it, oldest first. Moving each file before it is used means two
// hooks never hand in the same message.
func Take(dir, session string, kinds ...string) []Spooled {
	if !ValidSession(session) {
		return nil
	}
	pending := filepath.Join(dir, "pending", session)
	entries, err := os.ReadDir(pending)
	if err != nil {
		return nil
	}
	want := map[string]bool{}
	for _, k := range kinds {
		want[k] = true
	}
	taken := filepath.Join(dir, "taken", session)
	var out []Spooled
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(pending, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var s Spooled
		if json.Unmarshal(data, &s) != nil || !want[s.Kind] {
			continue
		}
		if os.MkdirAll(taken, 0o700) != nil {
			return out
		}
		s.file = filepath.Join(taken, e.Name())
		if os.Rename(path, s.file) != nil {
			continue
		}
		out = append(out, s)
	}
	return out
}

// Prune removes taken mail older than heldFor.
func (z *Spool) Prune() {
	cutoff := z.now().Add(-heldFor)
	sessions, _ := os.ReadDir(filepath.Join(z.Dir, "taken"))
	for _, s := range sessions {
		dir := filepath.Join(z.Dir, "taken", s.Name())
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if info, err := f.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(dir, f.Name()))
			}
		}
	}
}

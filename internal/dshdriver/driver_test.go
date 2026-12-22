package dshdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"crew-services/internal/crewcli"
	"crew-services/internal/fabricclient"
)

// fakeSession is one session of the fake web host.
type fakeSession struct {
	summary  SessionSummary
	active   bool
	running  bool
	inbox    []fakeItem
	gap      []fakeItem // taken from the inbox, user/message not yet written
	events   []Event
	turns    int
	notFound bool
	// wakes counts the turns a prompt started: session/prompt (queue or
	// steer) wakes an active agent with no turn running. Inject never does.
	wakes int
}

type fakeItem struct {
	rpcID string
	mode  string
}

// fakeHost is a DSH web host speaking the session API over HTTP: launch-token
// connect, cookie auth, session/list, state, events and prompt. Prompts are
// deduplicated as the real host does, on the inbox and the user messages
// only, so a repeat in the inbox-to-history gap is admitted again.
type fakeHost struct {
	t      *testing.T
	mu     sync.Mutex
	token  string
	cookie string
	gen    int
	// trustAll admits any caller without a cookie, like a host whose
	// trusted-network plugin admits loopback.
	trustAll bool
	server   *httptest.Server

	sessions map[string]*fakeSession
	order    []string
	// prompts records every session/prompt call as "session mode rpcId".
	prompts []string
	// onPrompt, when set, runs before a prompt is handled. It returns how to
	// answer: "" handles it normally, "drop-before" closes the connection
	// without admitting, "drop-after" admits and then closes the connection,
	// "drop-after-take" admits, takes the item into the gap and closes the
	// connection, "slow" admits and answers only after the client gave up,
	// or a host error code to refuse with.
	onPrompt func(n int, sessionID string) string
	// onState runs on every session/state call with its 1-based count.
	onState  func(n int, s *fakeSession)
	states   int
	connects int
	// injects records every dsh-crew-inject call as "session rpcId".
	injects []string
	// onInject, when set, runs before an inject is handled, like onPrompt:
	// "" handles it, "drop-before" or "drop-after" hang up before or after
	// inserting.
	onInject func(n int, s *fakeSession) string
	// noInject makes the host answer the inject route 404, as a web host
	// without the dsh-crew-inject plugin does.
	noInject bool
}

func newFakeHost(t *testing.T) *fakeHost {
	h := &fakeHost{t: t, token: "tok-1", sessions: map[string]*fakeSession{}}
	h.server = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.server.Close)
	return h
}

func (h *fakeHost) tokens(context.Context) (Credentials, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return Credentials{BaseURL: h.server.URL, Token: h.token}, nil
}

// restart is a `dsh web` restart: a new launch token, old cookies refused.
func (h *fakeHost) restart() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gen++
	h.token = fmt.Sprintf("tok-%d", h.gen+1)
	h.cookie = ""
}

func (h *fakeHost) add(id string, s SessionSummary, active, running bool) *fakeSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	s.SessionID = id
	if s.Cwd == "" && s.Origin != "subagent" {
		s.Cwd = "/tmp/" + id
	}
	if s.UpdatedAt == 0 {
		s.UpdatedAt = time.Now().UnixMilli()
	}
	fs := &fakeSession{summary: s, active: active, running: running}
	h.sessions[id] = fs
	h.order = append(h.order, id)
	return fs
}

func (h *fakeHost) session(id string) *fakeSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[id]
}

func (h *fakeHost) appendEvent(s *fakeSession, typ string, data any) {
	raw, _ := json.Marshal(data)
	s.events = append(s.events, Event{Type: typ, Seq: int64(len(s.events) + 1), Data: raw})
}

// take is the turn taking the first inbox item: it leaves the inbox before
// its user message is written.
func (h *fakeHost) take(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if len(s.inbox) == 0 {
		return
	}
	s.gap = append(s.gap, s.inbox[0])
	s.inbox = s.inbox[1:]
	s.running = true
	h.appendEvent(s, "agent/inbox/spliced", map[string]any{"removedCount": 1, "inserted": []any{}})
}

// commit writes the user messages of the taken items, each its own turn.
func (h *fakeHost) commit(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	for _, item := range s.gap {
		s.turns++
		h.appendEvent(s, "turn/start", map[string]any{"turn": s.turns})
		h.appendEvent(s, "user/message", map[string]any{"source": map[string]any{"kind": "user", "rpcId": item.rpcID}})
	}
	s.gap = nil
}

func (h *fakeHost) hasRequest(s *fakeSession, rpcID string) bool {
	for _, item := range s.inbox {
		if item.rpcID == rpcID {
			return true
		}
	}
	for _, e := range s.events {
		if e.Type != "user/message" {
			continue
		}
		var data struct {
			Source struct {
				RPCID string `json:"rpcId"`
			} `json:"source"`
		}
		if json.Unmarshal(e.Data, &data) == nil && data.Source.RPCID == rpcID {
			return true
		}
	}
	return false
}

func (h *fakeHost) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/connect" {
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.URL.Query().Get("token") != h.token || r.URL.Query().Get("interactions") != "none" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.connects++
		h.cookie = fmt.Sprintf("op-%d-%d", h.gen, h.connects)
		http.SetCookie(w, &http.Cookie{Name: "dsh-auth", Value: h.cookie, Path: "/"})
		w.Header().Set("Location", "./api/remote.mux")
		w.WriteHeader(http.StatusFound)
		return
	}
	cookie, err := r.Cookie("dsh-auth")
	h.mu.Lock()
	valid := h.trustAll || err == nil && h.cookie != "" && cookie.Value == h.cookie
	h.mu.Unlock()
	if !valid {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.URL.Path == InjectPath {
		h.serveInject(w, r)
		return
	}
	var envelope struct {
		RPCID   string `json:"rpcId"`
		Method  string `json:"method"`
		Payload struct {
			Args map[string]json.RawMessage `json:"args"`
		} `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil || "/api/"+envelope.Method != r.URL.Path {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	value, code := h.handle(w, envelope.Method, envelope.Payload.Args)
	if code == "hijacked" {
		return
	}
	result := map[string]any{"ok": true, "value": value}
	if code != "" {
		result = map[string]any{"ok": false, "error": map[string]any{"code": code, "message": "refused by the fake host"}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "server-response", "rpcId": envelope.RPCID, "result": result})
}

func hangUp(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func (h *fakeHost) handle(w http.ResponseWriter, method string, args map[string]json.RawMessage) (any, string) {
	var request struct {
		SessionID string `json:"sessionId"`
		RequestID string `json:"requestId"`
		Mode      string `json:"mode"`
		Address   struct {
			SessionID string `json:"sessionId"`
		} `json:"address"`
	}
	_ = json.Unmarshal(args["request"], &request)
	switch method {
	case "session/list":
		h.mu.Lock()
		defer h.mu.Unlock()
		items := []SessionSummary{}
		for _, id := range h.order {
			s := h.sessions[id]
			if s.notFound {
				continue
			}
			summary := s.summary
			summary.AgentAvailable, summary.Running = s.active, s.running
			items = append(items, summary)
		}
		return map[string]any{"items": items}, ""
	case "session/state":
		h.mu.Lock()
		defer h.mu.Unlock()
		s, ok := h.sessions[request.SessionID]
		if !ok || s.notFound {
			return nil, "session/not-found"
		}
		h.states++
		if h.onState != nil {
			h.onState(h.states, s)
		}
		if !s.active {
			return SessionState{Cursor: int64(len(s.events)), PendingInput: []string{}}, ""
		}
		queue := []QueuedItem{}
		for i, item := range s.inbox {
			placement := "queued"
			if item.mode == "steer" || item.mode == "inject" {
				placement = "steering"
			}
			queue = append(queue, QueuedItem{ID: fmt.Sprintf("q%d", i), Placement: placement, RPCID: item.rpcID})
		}
		return SessionState{Cursor: int64(len(s.events)), Active: true, Running: s.running, Queue: queue, PendingInput: []string{}}, ""
	case "session/events":
		h.mu.Lock()
		defer h.mu.Unlock()
		s, ok := h.sessions[request.Address.SessionID]
		if !ok || s.notFound {
			return nil, "session/not-found"
		}
		records := []any{}
		for _, e := range s.events {
			records = append(records, map[string]any{"type": "event", "event": e})
		}
		return map[string]any{"records": records, "hasMore": false, "cursor": len(s.events)}, ""
	case "session/prompt":
		h.mu.Lock()
		h.prompts = append(h.prompts, request.SessionID+" "+request.Mode+" "+request.RequestID)
		n := len(h.prompts)
		hook := h.onPrompt
		h.mu.Unlock()
		how := ""
		if hook != nil {
			how = hook(n, request.SessionID)
		}
		if how == "drop-before" {
			hangUp(w)
			return nil, "hijacked"
		}
		if strings.Contains(how, "/") {
			return nil, how
		}
		h.mu.Lock()
		s, ok := h.sessions[request.SessionID]
		if !ok || s.notFound {
			h.mu.Unlock()
			return nil, "session/not-found"
		}
		s.active = true // a cold session is resumed first
		if !h.hasRequest(s, request.RequestID) {
			if !s.running {
				s.wakes++
			}
			s.inbox = append(s.inbox, fakeItem{rpcID: request.RequestID, mode: request.Mode})
			h.appendEvent(s, "agent/inbox/spliced", map[string]any{"inserted": []any{map[string]any{"source": map[string]any{"kind": "user", "rpcId": request.RequestID}}}})
		}
		h.mu.Unlock()
		switch how {
		case "drop-after":
			hangUp(w)
			return nil, "hijacked"
		case "drop-after-take":
			h.take(request.SessionID)
			hangUp(w)
			return nil, "hijacked"
		case "slow":
			time.Sleep(300 * time.Millisecond)
		}
		return map[string]any{"accepted": true}, ""
	}
	return nil, "gateway/not-found"
}

// serveInject is the dsh-crew-inject plugin: agent.inject into the
// next-step inbox of a live root agent, deduplicated on the rpcId in the
// inbox and the history. It never wakes the agent.
func (h *fakeHost) serveInject(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	missing := h.noInject
	h.mu.Unlock()
	if missing {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var request struct {
		SessionID string `json:"sessionId"`
		RequestID string `json:"requestId"`
		Content   string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.SessionID == "" || request.RequestID == "" || request.Content == "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"accepted":false,"code":"gateway/bad-request"}`))
		return
	}
	h.mu.Lock()
	h.injects = append(h.injects, request.SessionID+" "+request.RequestID)
	n := len(h.injects)
	s, ok := h.sessions[request.SessionID]
	hook := h.onInject
	h.mu.Unlock()
	how := ""
	if hook != nil && ok {
		how = hook(n, s)
	}
	if how == "drop-before" {
		hangUp(w)
		return
	}
	h.mu.Lock()
	if !ok || !s.active || s.notFound {
		h.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"accepted":false,"code":"session/not-loaded"}`))
		return
	}
	if !h.hasRequest(s, request.RequestID) {
		s.inbox = append(s.inbox, fakeItem{rpcID: request.RequestID, mode: "inject"})
		h.appendEvent(s, "agent/inbox/spliced", map[string]any{"target": "next-step", "inserted": []any{map[string]any{"source": map[string]any{"kind": "user", "rpcId": request.RequestID}}}})
	}
	h.mu.Unlock()
	if how == "drop-after" {
		hangUp(w)
		return
	}
	_, _ = w.Write([]byte(`{"accepted":true}`))
}

func (h *fakeHost) injectCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.injects...)
}

// admitted counts the prompts with rpcID the session took in: inbox, gap and
// user messages.
func (h *fakeHost) admitted(id, rpcID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	n := 0
	for _, item := range append(append([]fakeItem{}, s.inbox...), s.gap...) {
		if item.rpcID == rpcID {
			n++
		}
	}
	for _, e := range s.events {
		if e.Type == "user/message" && strings.Contains(string(e.Data), `"`+rpcID+`"`) {
			n++
		}
	}
	return n
}

func (h *fakeHost) promptCalls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.prompts...)
}

// fakeFabric hands out scripted claims and records settlements.
type fakeFabric struct {
	mu         sync.Mutex
	bindings   map[string]fabricclient.Binding
	claims     map[string][]fabricclient.Claim
	claimReqs  []fabricclient.ClaimRequest
	begun      []string
	acked      []string
	unknown    []string
	released   []string
	failed     []string
	requeued   []fabricclient.NotInsertedRequest
	submitted  []fabricclient.MessageRequest
	seats      []fabricclient.Seat
	seatWrites []string
	// dispatching is what ListDispatching reports, less what was settled since.
	dispatching []fabricclient.Delivery
	holdings    map[string][]fabricclient.Holding
}

func newFakeFabric() *fakeFabric {
	return &fakeFabric{bindings: map[string]fabricclient.Binding{}, claims: map[string][]fabricclient.Claim{}}
}

func (f *fakeFabric) Register(_ context.Context, adapterID, instanceID string, _ time.Duration) (fabricclient.Lease, error) {
	return fabricclient.Lease{AdapterID: adapterID, InstanceID: instanceID, LeaseToken: "lease"}, nil
}
func (f *fakeFabric) Renew(_ context.Context, adapterID, token string, _ time.Duration) (fabricclient.Lease, error) {
	return fabricclient.Lease{AdapterID: adapterID, LeaseToken: token}, nil
}
func (f *fakeFabric) RegisterSessionAddress(_ context.Context, r fabricclient.SessionAddressRequest) (fabricclient.Binding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	address := "s/" + r.NativeKey
	binding := fabricclient.Binding{Address: address, Bound: true, AdapterID: r.AdapterID, Generation: 1, Revision: 1, Capabilities: r.Capabilities}
	f.bindings[address] = binding
	return binding, nil
}
func (f *fakeFabric) Claim(_ context.Context, r fabricclient.ClaimRequest) (fabricclient.Claim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claimReqs = append(f.claimReqs, r)
	next := f.claims[r.RecipientAddress]
	if len(next) == 0 {
		return fabricclient.Claim{Reason: "no_work"}, nil
	}
	f.claims[r.RecipientAddress] = next[1:]
	return next[0], nil
}
func (f *fakeFabric) Begin(_ context.Context, id string, r fabricclient.DispatchRequest) (fabricclient.Delivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.begun = append(f.begun, id+" "+r.NativeAttemptRef+" "+r.OperationID)
	return fabricclient.Delivery{DeliveryID: id, State: "dispatching"}, nil
}
func (f *fakeFabric) Release(_ context.Context, id string, _ fabricclient.ClaimTokenRequest) (fabricclient.Delivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, id)
	return fabricclient.Delivery{DeliveryID: id, State: "queued"}, nil
}
func (f *fakeFabric) Acknowledge(_ context.Context, id string, _ fabricclient.ReconcileRequest) (fabricclient.Delivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acked = append(f.acked, id)
	return fabricclient.Delivery{DeliveryID: id, State: "delivered"}, nil
}
func (f *fakeFabric) Fail(_ context.Context, id string, _ fabricclient.ReconcileRequest) (fabricclient.Delivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed = append(f.failed, id)
	return fabricclient.Delivery{DeliveryID: id, State: "failed"}, nil
}
func (f *fakeFabric) NotInserted(_ context.Context, id string, r fabricclient.NotInsertedRequest) (fabricclient.Delivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requeued = append(f.requeued, r)
	return fabricclient.Delivery{DeliveryID: id, State: "queued"}, nil
}
func (f *fakeFabric) Unknown(_ context.Context, id string, _ fabricclient.ReconcileRequest) (fabricclient.Delivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unknown = append(f.unknown, id)
	return fabricclient.Delivery{DeliveryID: id, State: "outcome_unknown"}, nil
}
func (f *fakeFabric) ListSeats(_ context.Context, _ fabricclient.SeatFilter) ([]fabricclient.Seat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seats, nil
}
func (f *fakeFabric) ListSeatHoldings(_ context.Context, seat string) ([]fabricclient.Holding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.holdings[seat], nil
}
func (f *fakeFabric) ListDispatching(_ context.Context, adapterID string) ([]fabricclient.Delivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fabricclient.Delivery
	for _, d := range f.dispatching {
		if d.ClaimOwnerAdapterID == adapterID && !slices.Contains(f.acked, d.DeliveryID) && !slices.Contains(f.unknown, d.DeliveryID) {
			out = append(out, d)
		}
	}
	return out, nil
}

// holding records that holder held seat under holdingID.
func (f *fakeFabric) holding(seat string, holdingID int64, holder string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.holdings == nil {
		f.holdings = map[string][]fabricclient.Holding{}
	}
	f.holdings[seat] = append(f.holdings[seat], fabricclient.Holding{SeatAddress: seat, HoldingID: holdingID, HolderAddress: holder})
}
func (f *fakeFabric) SeatWrite(_ context.Context, write, seat string, r fabricclient.SeatWriteRequest) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seatWrites = append(f.seatWrites, write+" "+seat+" "+r.SessionAddress)
	return json.RawMessage(`{"seat":{"address":"` + seat + `"},"holding":{"holding_id":1},"replayed":false}`), nil
}

// holdSeat makes holder (driven by adapterID) the holder of seat.
func (f *fakeFabric) holdSeat(seat string, generation int64, holder, adapterID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seats = append(f.seats, fabricclient.Seat{Address: seat, Generation: generation, State: "held", Holding: &fabricclient.Holding{SeatAddress: seat, HoldingID: 1, HolderAddress: holder, HolderAdapterID: adapterID}})
}

func (f *fakeFabric) Submit(_ context.Context, request fabricclient.MessageRequest) (fabricclient.SubmittedMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitted = append(f.submitted, request)
	return fabricclient.SubmittedMessage{Message: fabricclient.Message{MessageID: "m-" + request.OperationID, SenderAddress: request.SenderAddress, RecipientAddress: request.RecipientAddress}}, nil
}

func (f *fakeFabric) queue(address string, claims ...fabricclient.Claim) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims[address] = append(f.claims[address], claims...)
}

func claimFor(address, deliveryID, action, policy string) fabricclient.Claim {
	return fabricclient.Claim{
		Claimed:        true,
		ClaimToken:     "token-" + deliveryID,
		DispatchAction: action,
		Message:        &fabricclient.Message{MessageID: "m-" + deliveryID, Body: "hello", SenderAddress: "system/test", RecipientAddress: address, ActivationPolicy: policy},
		Delivery:       &fabricclient.Delivery{DeliveryID: deliveryID, RecipientAddress: address, State: "claimed", DispatchAction: action, AttemptCount: 1},
	}
}

type harness struct {
	host   *fakeHost
	fabric *fakeFabric
	d      *Driver
	// duringWait runs while the driver waits out the reconcile window.
	duringWait func()
	waits      int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{host: newFakeHost(t), fabric: newFakeFabric()}
	web := NewWebHost(h.host.tokens)
	web.promptTimeout = 150 * time.Millisecond
	h.d = NewDriver(h.fabric, web, time.Now, Defaults(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.d.sleep = func(ctx context.Context, _ time.Duration) error {
		h.waits++
		if h.duringWait != nil {
			h.duringWait()
		}
		return nil
	}
	if err := h.d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) pump(t *testing.T) {
	t.Helper()
	if err := h.d.Pump(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoveryRegistersRootSessionsOnly(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-root", SessionSummary{}, true, false)
	h.host.add("session-cold", SessionSummary{}, false, false)
	h.host.add("child", SessionSummary{Origin: "subagent", ParentSessionID: "session-root"}, false, false)
	h.host.add("session-blank", SessionSummary{Blank: true}, true, false)
	h.host.add("session-old", SessionSummary{UpdatedAt: time.Now().Add(-30 * 24 * time.Hour).UnixMilli()}, false, false)
	h.pump(t)
	got := map[string]string{}
	for _, s := range h.d.Sessions() {
		got[s.NativeID] = s.State
	}
	want := map[string]string{"session-root": "idle", "session-cold": "not loaded"}
	if len(got) != len(want) || got["session-root"] != "idle" || got["session-cold"] != "not loaded" {
		t.Fatalf("sessions = %v, want %v", got, want)
	}
	// A blank session that asked for its address keeps it.
	if _, err := h.d.Address(context.Background(), "session-blank"); err != nil {
		t.Fatal(err)
	}
	h.pump(t)
	if len(h.d.Sessions()) != 3 {
		t.Fatalf("sessions after address = %+v", h.d.Sessions())
	}
	// A subagent's commands send as its parent session.
	address, err := h.d.Address(context.Background(), "child")
	if err != nil || address != "s/session-root" {
		t.Fatalf("subagent address = %q, %v", address, err)
	}
}

func TestPolicyMapsToPromptMode(t *testing.T) {
	cases := []struct {
		name, action, policy, mode string
		running, active            bool
	}{
		{"idle next_turn queues", "deliver_at_idle", "next_turn", "queue", false, true},
		{"idle next_step steers", "deliver_at_idle", "next_step", "steer", false, true},
		{"busy next_step steers", "deliver_next_step", "next_step", "steer", true, true},
		{"busy next_turn queues", "register_next_turn", "next_turn", "queue", true, true},
		{"cold next_turn queues and resumes", "wake_then_deliver", "next_turn", "queue", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.host.add("session-a", SessionSummary{}, tc.active, tc.running)
			// The first pass registers the session and claims for it.
			h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", tc.action, tc.policy))
			h.pump(t)
			calls := h.host.promptCalls()
			if len(calls) != 1 || calls[0] != "session-a "+tc.mode+" crew-delivery:d1" {
				t.Fatalf("prompts = %v", calls)
			}
			if len(h.fabric.acked) != 1 || h.waits != 0 {
				t.Fatalf("acked = %v, waits = %d", h.fabric.acked, h.waits)
			}
			if !h.host.session("session-a").active {
				t.Fatal("session was not resumed")
			}
			if len(h.fabric.begun) != 1 || !strings.HasPrefix(h.fabric.begun[0], "d1 dsh:d1 crew-dsh/begin/d1") {
				t.Fatalf("begun = %v", h.fabric.begun)
			}
		})
	}
}

func TestAvailabilityFollowsTheSessionList(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-busy", SessionSummary{}, true, true)
	h.host.add("session-idle", SessionSummary{}, true, false)
	h.host.add("session-cold", SessionSummary{}, false, false)
	h.pump(t) // pass 1 claims cold sessions too
	got := map[string]string{}
	for _, r := range h.fabric.claimReqs {
		got[r.RecipientAddress] = r.Availability
	}
	if got["s/session-busy"] != "busy" || got["s/session-idle"] != "idle" || got["s/session-cold"] != "inactive" {
		t.Fatalf("availability = %v", got)
	}
	h.fabric.claimReqs = nil
	h.pump(t) // pass 2 skips cold sessions
	for _, r := range h.fabric.claimReqs {
		if r.RecipientAddress == "s/session-cold" {
			t.Fatal("cold session claimed on every pass")
		}
	}
}

// noWakeSettled checks a no_wake delivery of d1 to session-a went in through
// the inject route only, started no turn, and was acknowledged.
func noWakeSettled(t *testing.T, h *harness, turnsBefore int) {
	t.Helper()
	s := h.host.session("session-a")
	if calls := h.host.promptCalls(); len(calls) != 0 {
		t.Fatalf("no_wake went through session/prompt: %v", calls)
	}
	if s.wakes != 0 || s.turns != turnsBefore {
		t.Fatalf("no_wake started a turn: wakes %d, turns %d -> %d", s.wakes, turnsBefore, s.turns)
	}
	if n := h.host.admitted("session-a", "crew-delivery:d1"); n != 1 {
		t.Fatalf("message held %d times, want once in the next-step inbox", n)
	}
	if len(h.fabric.acked) != 1 || len(h.fabric.requeued)+len(h.fabric.unknown)+len(h.fabric.released) != 0 {
		t.Fatalf("acked %v requeued %+v unknown %v released %v", h.fabric.acked, h.fabric.requeued, h.fabric.unknown, h.fabric.released)
	}
}

func TestNoWakeNeverStartsATurn(t *testing.T) {
	t.Run("busy no_wake is injected", func(t *testing.T) {
		h := newHarness(t)
		h.host.add("session-a", SessionSummary{}, true, true)
		h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_next_step", "no_wake"))
		h.pump(t)
		if calls := h.host.injectCalls(); len(calls) != 1 || calls[0] != "session-a crew-delivery:d1" {
			t.Fatalf("injects = %v", calls)
		}
		noWakeSettled(t, h, 0)
	})
	t.Run("turn ends after the final state read, before admission", func(t *testing.T) {
		// The R10454-1 race: every state read says running, and the turn ends
		// just before the host admits the message. A steer here woke the
		// agent; an inject leaves it in the next-step inbox for the next turn.
		h := newHarness(t)
		h.host.add("session-a", SessionSummary{}, true, true)
		h.pump(t)
		h.host.onInject = func(_ int, s *fakeSession) string {
			h.host.mu.Lock()
			s.running = false
			h.host.mu.Unlock()
			return ""
		}
		h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_next_step", "no_wake"))
		h.pump(t)
		noWakeSettled(t, h, 0)
		if h.host.session("session-a").running {
			t.Fatal("the session is running again")
		}
	})
	t.Run("idle at dispatch: inserted, no turn started", func(t *testing.T) {
		h := newHarness(t)
		h.host.add("session-a", SessionSummary{}, true, false)
		h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_next_step", "no_wake"))
		h.pump(t)
		noWakeSettled(t, h, 0)
	})
	t.Run("ambiguous inject is reconciled, not resent", func(t *testing.T) {
		h := newHarness(t)
		h.host.add("session-a", SessionSummary{}, true, true)
		h.host.onInject = func(int, *fakeSession) string { return "drop-after" }
		h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_next_step", "no_wake"))
		h.pump(t)
		if len(h.host.injectCalls()) != 1 || h.waits != 1 {
			t.Fatalf("injects %v waits %d", h.host.injectCalls(), h.waits)
		}
		noWakeSettled(t, h, 0)
	})
	t.Run("plugin missing: not inserted, never steered", func(t *testing.T) {
		h := newHarness(t)
		h.host.add("session-a", SessionSummary{}, true, true)
		h.host.noInject = true
		h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_next_step", "no_wake"))
		h.pump(t)
		if calls := h.host.promptCalls(); len(calls) != 0 {
			t.Fatalf("no_wake fell back to session/prompt: %v", calls)
		}
		if len(h.fabric.requeued) != 1 || h.fabric.requeued[0].Reason != "inject_unavailable" || len(h.fabric.acked)+len(h.fabric.unknown) != 0 {
			t.Fatalf("requeued %+v acked %v unknown %v", h.fabric.requeued, h.fabric.acked, h.fabric.unknown)
		}
		if h.host.admitted("session-a", "crew-delivery:d1") != 0 {
			t.Fatal("the message went in")
		}
		h.fabric.claimReqs = nil
		h.pump(t)
		if len(h.fabric.claimReqs) != 0 {
			t.Fatal("the session was claimed again at once")
		}
	})
}

func TestAmbiguousPromptInsideTheWindowIsReconciledNotResent(t *testing.T) {
	// The host admits the prompt, the turn takes it out of the inbox, and the
	// response is lost before the user message is written: an immediate
	// repeat would land in the gap and run a second turn.
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	h.host.onPrompt = func(n int, _ string) string { return "drop-after-take" }
	h.duringWait = func() { h.host.commit("session-a") }
	h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn"))
	h.pump(t)
	if calls := h.host.promptCalls(); len(calls) != 1 {
		t.Fatalf("prompt sent %d times: %v", len(calls), calls)
	}
	if h.waits != 1 || len(h.fabric.acked) != 1 || len(h.fabric.unknown) != 0 {
		t.Fatalf("waits %d acked %v unknown %v", h.waits, h.fabric.acked, h.fabric.unknown)
	}
	if n := h.host.admitted("session-a", "crew-delivery:d1"); n != 1 || h.host.session("session-a").turns != 1 {
		t.Fatalf("admitted %d times, %d turns", n, h.host.session("session-a").turns)
	}
}

func TestAmbiguousPromptStillInTheGapCountsAsAdmitted(t *testing.T) {
	// Even if the window has not closed when the check runs, the inbox
	// admission is in the session log.
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	h.host.onPrompt = func(int, string) string { return "drop-after-take" }
	h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn"))
	h.pump(t)
	if len(h.host.promptCalls()) != 1 || len(h.fabric.acked) != 1 {
		t.Fatalf("prompts %v acked %v", h.host.promptCalls(), h.fabric.acked)
	}
}

func TestAmbiguousPromptAbsentAfterTheWindowIsSentOnceMore(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	h.host.onPrompt = func(n int, _ string) string {
		if n == 1 {
			return "drop-before"
		}
		return ""
	}
	h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn"))
	h.pump(t)
	calls := h.host.promptCalls()
	if len(calls) != 2 || calls[0] != calls[1] {
		t.Fatalf("prompts = %v, want the same request twice", calls)
	}
	if h.waits != 1 || len(h.fabric.acked) != 1 || h.host.admitted("session-a", "crew-delivery:d1") != 1 {
		t.Fatalf("waits %d acked %v admitted %d", h.waits, h.fabric.acked, h.host.admitted("session-a", "crew-delivery:d1"))
	}
}

func TestSecondAmbiguousPromptIsOutcomeUnknown(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	h.host.onPrompt = func(int, string) string { return "drop-before" }
	h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn"))
	h.pump(t)
	if len(h.host.promptCalls()) != 2 || len(h.fabric.unknown) != 1 || len(h.fabric.acked) != 0 {
		t.Fatalf("prompts %v unknown %v acked %v", h.host.promptCalls(), h.fabric.unknown, h.fabric.acked)
	}
}

func TestTimedOutPromptIsNeverResent(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	h.host.onPrompt = func(int, string) string { return "slow" }
	h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn"))
	h.pump(t)
	// The slow prompt was admitted, so the check finds it.
	if len(h.host.promptCalls()) != 1 || len(h.fabric.acked) != 1 {
		t.Fatalf("prompts %v acked %v", h.host.promptCalls(), h.fabric.acked)
	}

	h2 := newHarness(t)
	h2.host.add("session-a", SessionSummary{}, true, false)
	h2.pump(t)
	release := make(chan struct{})
	h2.host.onPrompt = func(int, string) string { <-release; return "" }
	h2.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn"))
	h2.pump(t)
	close(release)
	if len(h2.host.promptCalls()) != 1 || len(h2.fabric.unknown) != 1 {
		t.Fatalf("prompts %v unknown %v", h2.host.promptCalls(), h2.fabric.unknown)
	}
}

func TestRefusedPromptIsNotInsertedAndBacksOff(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	h.host.onPrompt = func(int, string) string { return "session/model-unavailable" }
	h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn"))
	h.pump(t)
	if len(h.fabric.requeued) != 1 || h.fabric.requeued[0].Reason != "prompt_refused" || len(h.host.promptCalls()) != 1 {
		t.Fatalf("requeued %+v prompts %v", h.fabric.requeued, h.host.promptCalls())
	}
	h.fabric.claimReqs = nil
	h.pump(t)
	if len(h.fabric.claimReqs) != 0 {
		t.Fatal("a refusing session was claimed again at once")
	}
}

func TestDeletedSessionFailsTheDelivery(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	h.host.onPrompt = func(int, string) string { return "session/not-found" }
	h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn"))
	h.pump(t)
	if len(h.fabric.failed) != 1 || len(h.fabric.requeued) != 0 {
		t.Fatalf("failed %v requeued %v", h.fabric.failed, h.fabric.requeued)
	}
}

func TestInFlightDispatchIsReconciledNotResent(t *testing.T) {
	for _, held := range []bool{true, false} {
		h := newHarness(t)
		s := h.host.add("session-a", SessionSummary{}, true, false)
		h.pump(t)
		if held {
			h.host.mu.Lock()
			s.inbox = append(s.inbox, fakeItem{rpcID: "crew-delivery:d1", mode: "queue"})
			h.host.mu.Unlock()
		}
		head := fabricclient.Delivery{DeliveryID: "d1", State: "dispatching", NativeAttemptRef: "dsh:d1", ClaimOwnerAdapterID: "crew-dsh"}
		h.fabric.queue("s/session-a", fabricclient.Claim{Reason: "head_dispatching", Head: &head})
		h.pump(t)
		if len(h.host.promptCalls()) != 0 || h.waits != 1 {
			t.Fatalf("held=%v: prompts %v waits %d", held, h.host.promptCalls(), h.waits)
		}
		if held && len(h.fabric.acked) != 1 || !held && len(h.fabric.unknown) != 1 {
			t.Fatalf("held=%v: acked %v unknown %v", held, h.fabric.acked, h.fabric.unknown)
		}
	}
}

func TestHostRestartReconnectsWithTheNewToken(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	h.host.restart()
	h.fabric.queue("s/session-a", claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn"))
	h.pump(t)
	if len(h.fabric.acked) != 1 || len(h.host.promptCalls()) != 1 {
		t.Fatalf("acked %v prompts %v", h.fabric.acked, h.host.promptCalls())
	}
}

func TestLogTokensReadsTheLastLaunchLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.log")
	log := "dsh web: http://127.0.0.1:3081/?token=old\nother output\ndsh web: http://127.0.0.1:3081/?token=new-1_2\n"
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := LogTokens(path, "")(context.Background())
	if err != nil || creds.Token != "new-1_2" || creds.BaseURL != "http://127.0.0.1:3081" {
		t.Fatalf("creds = %+v, %v", creds, err)
	}
	if _, err := LogTokens(filepath.Join(t.TempDir(), "missing.log"), "")(context.Background()); err == nil {
		t.Fatal("a missing log gave credentials")
	}
}

func TestParseLaunchLine(t *testing.T) {
	log := "dsh web: http://127.0.0.1:3080/?token=old\nnoise\ndsh web: http://127.0.0.1:3080/?token=Ab-_9.x~\n"
	creds, ok := ParseLaunchLine(log)
	if !ok || creds.BaseURL != "http://127.0.0.1:3080" || creds.Token != "Ab-_9.x~" {
		t.Fatalf("got %+v %v", creds, ok)
	}
	if _, ok := ParseLaunchLine("nothing here"); ok {
		t.Fatal("parsed a log without a launch line")
	}
}

func TestDefiniteAndTimeoutClassification(t *testing.T) {
	if !Definite(&RemoteError{Code: "session/agent-busy"}) || !Definite(&notSentError{errors.New("dial")}) {
		t.Fatal("refusals are definite")
	}
	if Definite(errors.New("EOF")) || !Timeout(fmt.Errorf("x: %w", context.DeadlineExceeded)) {
		t.Fatal("classification")
	}
}

func TestHandlerSendAndWho(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	server := httptest.NewServer(Handler(h.d))
	defer server.Close()
	result, err := crewcli.Send(context.Background(), server.URL, crewcli.SendRequest{From: "session-a", To: "s/other", Body: "hi", OperationID: "op1", Policy: "next_step"})
	if err != nil || result.From != "s/session-a" {
		t.Fatalf("send = %+v, %v", result, err)
	}
	if got := h.fabric.submitted[0]; got.ProducerID != "crew-dsh" || got.ActivationPolicy != "next_step" || got.SenderAddress != "s/session-a" {
		t.Fatalf("submitted %+v", got)
	}
	sessions, skipped := crewcli.Who(context.Background(), map[string]string{"dsh": server.URL})
	if len(skipped) != 0 || len(sessions) != 1 || sessions[0].Runtime != "dsh" || sessions[0].Address != "s/session-a" {
		t.Fatalf("who = %+v %v", sessions, skipped)
	}
}

func TestRenderedPromptNamesTheReplyCommand(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	var text string
	h.d.native = &capture{Native: h.d.native, text: &text}
	claim := claimFor("s/session-a", "d1", "deliver_at_idle", "next_turn")
	claim.Message.SenderAddress = "s/peer"
	h.fabric.queue("s/session-a", claim)
	h.pump(t)
	if !strings.Contains(text, "crew message m-d1") || !strings.HasSuffix(text, `crew-dsh send --to s/peer "your reply"`) {
		t.Fatalf("text = %q", text)
	}
}

type capture struct {
	Native
	text *string
}

func (c *capture) Prompt(ctx context.Context, p PromptRequest) error {
	*c.text = p.Text
	return c.Native.Prompt(ctx, p)
}

func TestSeatMailIsPromptedIntoTheHolder(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	h.fabric.holdSeat("crew.reviewer", 3, "s/session-a", "crew-dsh")
	var text string
	h.d.native = &capture{Native: h.d.native, text: &text}
	claim := claimFor("crew.reviewer", "d1", "deliver_at_idle", "next_turn")
	claim.HolderAddress = "s/session-a"
	claim.Message.SenderAddress = "s/peer"
	h.fabric.queue("crew.reviewer", claim)
	h.pump(t)
	if calls := h.host.promptCalls(); len(calls) != 1 || calls[0] != "session-a queue crew-delivery:d1" {
		t.Fatalf("prompts = %v", calls)
	}
	if !strings.HasPrefix(text, "Crew message to your seat crew.reviewer from s/peer") || !strings.HasSuffix(text, `crew-dsh send --as crew.reviewer --to s/peer "your reply"`) {
		t.Fatalf("text = %q", text)
	}
	for _, r := range h.fabric.claimReqs {
		if r.RecipientAddress == "crew.reviewer" && r.RecipientGeneration != 3 {
			t.Fatalf("claimed the seat at generation %d", r.RecipientGeneration)
		}
	}
}

func TestHandlerSeatWriteAndSendAsSeat(t *testing.T) {
	h := newHarness(t)
	h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	server := httptest.NewServer(Handler(h.d))
	defer server.Close()
	request := crewcli.SeatRequest{From: "session-a", Write: "take", Seat: "crew.reviewer", OperationID: "op-take"}
	data, _ := json.Marshal(request)
	resp, err := http.Post(server.URL+"/v1/seat-write", "application/json", strings.NewReader(string(data)))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("seat write = %v, %v", resp, err)
	}
	resp.Body.Close()
	if len(h.fabric.seatWrites) != 1 || h.fabric.seatWrites[0] != "take crew.reviewer s/session-a" {
		t.Fatalf("seat writes = %v", h.fabric.seatWrites)
	}
	if _, err := crewcli.Send(context.Background(), server.URL, crewcli.SendRequest{From: "session-a", To: "s/other", Body: "hi", OperationID: "op1", AsSeat: "crew.reviewer"}); err != nil {
		t.Fatal(err)
	}
	if got := h.fabric.submitted[0]; got.AsSeat != "crew.reviewer" || got.SenderAddress != "s/session-a" || got.ActivationPolicy != "next_step" {
		t.Fatalf("submitted %+v", got)
	}
}

// seatHead is seat mail this driver left dispatching under holding.
func seatHead(seat, deliveryID string, holding int64) fabricclient.Delivery {
	return fabricclient.Delivery{DeliveryID: deliveryID, RecipientAddress: seat, State: "dispatching", NativeAttemptRef: "dsh:" + deliveryID, ClaimOwnerAdapterID: "crew-dsh", ClaimHoldingID: holding}
}

// After the seat passed to another session of this driver, seat mail left in
// flight is looked for in the session it went to, not in the new holder's,
// and the seat's queue then moves on into the new holder.
func TestSeatDispatchIsReconciledInTheOldHoldersSession(t *testing.T) {
	h := newHarness(t)
	old := h.host.add("session-a", SessionSummary{}, true, false)
	h.host.add("session-b", SessionSummary{}, true, false)
	h.pump(t)
	seat := "crew.reviewer"
	h.fabric.holding(seat, 1, "s/session-a")
	h.fabric.holding(seat, 2, "s/session-b")
	h.fabric.holdSeat(seat, 1, "s/session-b", "crew-dsh")
	h.host.mu.Lock()
	old.inbox = append(old.inbox, fakeItem{rpcID: "crew-delivery:d1", mode: "queue"})
	h.host.mu.Unlock()
	head := seatHead(seat, "d1", 1)
	h.fabric.queue(seat, fabricclient.Claim{Reason: "head_dispatching", Head: &head})
	next := claimFor(seat, "d2", "deliver_at_idle", "next_turn")
	next.HolderAddress = "s/session-b"
	h.fabric.queue(seat, next)
	h.pump(t)
	h.pump(t)
	if len(h.fabric.unknown) != 0 || !slices.Equal(h.fabric.acked, []string{"d1", "d2"}) {
		t.Fatalf("acked %v unknown %v; want d1 settled from session-a, then d2", h.fabric.acked, h.fabric.unknown)
	}
	if calls := h.host.promptCalls(); !slices.Equal(calls, []string{"session-b queue crew-delivery:d2"}) {
		t.Fatalf("prompts = %v", calls)
	}
}

// After the seat passed to another driver's session, no claim of this driver
// reaches its seat mail in flight, so each pass settles it from the fabric's
// list of its own dispatches.
func TestSeatDispatchIsSettledAfterAHandoverToAnotherDriver(t *testing.T) {
	h := newHarness(t)
	old := h.host.add("session-a", SessionSummary{}, true, false)
	h.pump(t)
	seat := "crew.reviewer"
	h.fabric.holding(seat, 1, "s/session-a")
	h.fabric.holding(seat, 2, "s/elsewhere")
	h.fabric.holdSeat(seat, 1, "s/elsewhere", "crew-claude")
	h.host.mu.Lock()
	old.inbox = append(old.inbox, fakeItem{rpcID: "crew-delivery:d1", mode: "queue"})
	h.host.mu.Unlock()
	h.fabric.mu.Lock()
	h.fabric.dispatching = []fabricclient.Delivery{seatHead(seat, "d1", 1)}
	h.fabric.mu.Unlock()
	h.pump(t)
	if !slices.Equal(h.fabric.acked, []string{"d1"}) || len(h.fabric.unknown) != 0 {
		t.Fatalf("acked %v unknown %v", h.fabric.acked, h.fabric.unknown)
	}
	for _, r := range h.fabric.claimReqs {
		if r.RecipientAddress == seat {
			t.Fatalf("claimed the seat it no longer holds: %+v", r)
		}
	}
}

// With no launch token to be found, the host is called without one at its
// trusted URL, which a host that admits loopback answers; one that does not is
// reported unreachable.
func TestWebHostCallsATrustedHostWithoutAToken(t *testing.T) {
	host := newFakeHost(t)
	host.add("session-a", SessionSummary{}, true, false)
	noToken := func(context.Context) (Credentials, error) {
		return Credentials{}, errors.New("no dsh web launch token in the journal")
	}
	web := NewWebHost(noToken)
	web.Trusted = host.server.URL + "/"
	if _, err := web.List(context.Background()); err == nil {
		t.Fatal("listed sessions from a host that wants a token")
	} else if !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("refusal = %v", err)
	}
	host.mu.Lock()
	host.trustAll = true
	host.mu.Unlock()
	sessions, err := web.List(context.Background())
	if err != nil || len(sessions) != 1 || sessions[0].SessionID != "session-a" {
		t.Fatalf("sessions = %+v, %v", sessions, err)
	}
	if host.connects != 0 {
		t.Fatalf("connected %d times without a token", host.connects)
	}
}

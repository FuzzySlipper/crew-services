package claudedriver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"crew-services/internal/crewcli"
	"crew-services/internal/fabricclient"
)

// Capabilities this driver advertises on every session binding. It cannot
// start a Claude Code process, so it never claims wake_inactive. It does not
// claim durable_next_turn either: Claude Code's own follow-up queue is in
// memory, so next_turn work for a busy session stays in the fabric until the
// Stop hook reports the session idle.
var Capabilities = []string{"deliver_next_step", "deliver_when_idle"}

// Fabric is the part of the fabric API the driver uses.
type Fabric interface {
	Register(ctx context.Context, adapterID, instanceID string, duration time.Duration) (fabricclient.Lease, error)
	Renew(ctx context.Context, adapterID, token string, duration time.Duration) (fabricclient.Lease, error)
	RegisterSessionAddress(ctx context.Context, request fabricclient.SessionAddressRequest) (fabricclient.Binding, error)
	Claim(ctx context.Context, request fabricclient.ClaimRequest) (fabricclient.Claim, error)
	Begin(ctx context.Context, deliveryID string, request fabricclient.DispatchRequest) (fabricclient.Delivery, error)
	Release(ctx context.Context, deliveryID string, request fabricclient.ClaimTokenRequest) (fabricclient.Delivery, error)
	Acknowledge(ctx context.Context, deliveryID string, request fabricclient.ReconcileRequest) (fabricclient.Delivery, error)
	Unknown(ctx context.Context, deliveryID string, request fabricclient.ReconcileRequest) (fabricclient.Delivery, error)
	Submit(ctx context.Context, request fabricclient.MessageRequest) (fabricclient.SubmittedMessage, error)
	ListSeats(ctx context.Context, filter fabricclient.SeatFilter) ([]fabricclient.Seat, error)
	ListSeatHoldings(ctx context.Context, seat string) ([]fabricclient.Holding, error)
	ListDispatching(ctx context.Context, adapterID string) ([]fabricclient.Delivery, error)
	SeatWrite(ctx context.Context, write, seat string, request fabricclient.SeatWriteRequest) (json.RawMessage, error)
}

type Config struct {
	AdapterID     string
	InstanceID    string
	StatePath     string
	LeaseDuration time.Duration
	ClaimDuration time.Duration
	// ProjectsDir is Claude Code's transcript root (~/.claude/projects), used
	// when a session registered without a transcript path.
	ProjectsDir string
	// AcceptTimeout bounds how long a posted message may go without entering
	// the conversation before the delivery becomes outcome_unknown, which lets
	// the address's next message through.
	AcceptTimeout time.Duration
	// QueuedTimeout bounds how long after posting the driver keeps looking for
	// a message whose outcome is unknown. The session may only have queued it,
	// for example behind a long tool call.
	QueuedTimeout time.Duration
}

// Session is the driver-private record for one Claude Code session. The
// socket path and token change whenever the process restarts, so they live
// here rather than in the fabric binding.
type Session struct {
	SessionID  string    `json:"session_id"`
	Socket     string    `json:"socket"`
	Token      string    `json:"token,omitempty"`
	Cwd        string    `json:"cwd,omitempty"`
	Transcript string    `json:"transcript,omitempty"`
	Address    string    `json:"address"`
	Generation int64     `json:"generation"`
	Busy       bool      `json:"busy"`
	SeenAt     time.Time `json:"seen_at"`
}

// Registration is what a SessionStart hook reports about a session.
type Registration struct {
	SessionID  string
	Socket     string
	Token      string
	Cwd        string
	Transcript string
}

// Dispatch is a message posted to a session's inbox and not yet settled. The
// socket accepting the frame says nothing about whether the session took it,
// so the delivery stays dispatching until the session's transcript shows the
// message in the conversation.
type Dispatch struct {
	DeliveryID string `json:"delivery_id"`
	MessageID  string `json:"message_id"`
	MsgID      string `json:"msg_id"`
	Ref        string `json:"native_attempt_ref"`
	SessionID  string `json:"session_id"`
	Socket     string `json:"socket"`
	Transcript string `json:"transcript"`
	Offset     int64  `json:"offset"`
	// Via is "hook" for a message returned as an in-turn hook's
	// additionalContext, and empty for an inbox post.
	Via string `json:"via,omitempty"`
	// Unknown records that the delivery was settled outcome_unknown. The
	// driver goes on looking for it; see settleLate.
	Unknown bool `json:"unknown,omitempty"`
	// Inserted records that the transcript showed the message in the
	// conversation. It is saved before the acknowledgement is sent, so a failed
	// acknowledgement is retried (with the same operation ID) instead of being
	// lost behind an offset that already moved past the evidence.
	Inserted bool      `json:"inserted,omitempty"`
	PostedAt time.Time `json:"posted_at"`
}

type Driver struct {
	// Lookup, when set, names a message's sender session; see crewcli.Lookup.
	Lookup func(ctx context.Context, address string) (crewcli.SessionInfo, bool)

	fabric Fabric
	inbox  Inbox
	now    func() time.Time
	cfg    Config
	log    *slog.Logger

	mu       sync.Mutex
	lease    fabricclient.Lease
	sessions map[string]*Session
	// dispatches are keyed by delivery ID.
	dispatches map[string]*Dispatch
	pumpMu     sync.Mutex
	passes     int
	// goneSince is the pass on which each session was first seen inactive.
	goneSince map[string]int
	wake      chan struct{}
	// noWakeHeld marks sessions whose fabric head is a no_wake message the
	// pump released, so passes do not keep claiming it while it waits for an
	// in-turn hook. Any hook from the session clears it.
	noWakeHeld map[string]time.Time
	// seats are the seats this driver's sessions hold, by holder address, as
	// the last pass read them. Their mail is claimed at the seat and delivered
	// into the holder like the holder's own.
	seats map[string][]fabricclient.SeatRoute
}

// noWakeHoldFor is how long the pump leaves a released no_wake head alone
// before it looks again (a lost hook call must not strand it).
const noWakeHoldFor = 30 * time.Second

// turnContextBudget bounds the driver's side of an in-turn hook call, well
// inside the hook's own 1.5s.
const turnContextBudget = time.Second

func New(fabric Fabric, inbox Inbox, now func() time.Time, cfg Config, log *slog.Logger) (*Driver, error) {
	if cfg.LeaseDuration == 0 {
		cfg.LeaseDuration = 5 * time.Minute
	}
	if cfg.ClaimDuration == 0 {
		cfg.ClaimDuration = time.Minute
	}
	if cfg.AcceptTimeout == 0 {
		cfg.AcceptTimeout = 2 * time.Minute
	}
	if cfg.QueuedTimeout == 0 {
		cfg.QueuedTimeout = 6 * time.Hour
	}
	d := &Driver{fabric: fabric, inbox: inbox, now: now, cfg: cfg, log: log, sessions: map[string]*Session{}, dispatches: map[string]*Dispatch{}, wake: make(chan struct{}, 1), noWakeHeld: map[string]time.Time{}, seats: map[string][]fabricclient.SeatRoute{}}
	if err := d.load(); err != nil {
		return nil, err
	}
	return d, nil
}

// Start takes the adapter lease. Re-registering after a restart replaces the
// previous instance's lease.
func (d *Driver) Start(ctx context.Context) error {
	lease, err := d.fabric.Register(ctx, d.cfg.AdapterID, d.cfg.InstanceID, d.cfg.LeaseDuration)
	if err != nil {
		return fmt.Errorf("register adapter: %w", err)
	}
	d.mu.Lock()
	d.lease = lease
	d.mu.Unlock()
	d.refreshCapabilities(ctx)
	return nil
}

// refreshCapabilities re-registers every known session so its binding carries
// the current Capabilities (an older build claimed durable_next_turn).
// Registration is idempotent and keeps the address and generation.
func (d *Driver) refreshCapabilities(ctx context.Context) {
	for _, s := range d.snapshot() {
		binding, err := d.fabric.RegisterSessionAddress(ctx, fabricclient.SessionAddressRequest{AdapterID: d.cfg.AdapterID, LeaseToken: d.leaseToken(), NativeKey: s.SessionID, Capabilities: Capabilities})
		if err != nil {
			d.log.Warn("refresh session capabilities", "session", s.SessionID, "error", err)
			continue
		}
		d.mu.Lock()
		if current, ok := d.sessions[s.SessionID]; ok {
			current.Address, current.Generation = binding.Address, binding.Generation
		}
		d.mu.Unlock()
	}
}

func (d *Driver) leaseToken() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lease.LeaseToken
}

// RegisterSession records a session's inbox and returns its crew address.
func (d *Driver) RegisterSession(ctx context.Context, r Registration) (string, error) {
	if r.SessionID == "" || r.Socket == "" {
		return "", errors.New("session_id and socket are required")
	}
	binding, err := d.fabric.RegisterSessionAddress(ctx, fabricclient.SessionAddressRequest{AdapterID: d.cfg.AdapterID, LeaseToken: d.leaseToken(), NativeKey: r.SessionID, Capabilities: Capabilities})
	if err != nil {
		return "", fmt.Errorf("register session address: %w", err)
	}
	d.mu.Lock()
	delete(d.noWakeHeld, r.SessionID)
	d.sessions[r.SessionID] = &Session{SessionID: r.SessionID, Socket: r.Socket, Token: r.Token, Cwd: r.Cwd, Transcript: r.Transcript, Address: binding.Address, Generation: binding.Generation, SeenAt: d.now().UTC()}
	err = d.saveLocked()
	d.mu.Unlock()
	d.Poke()
	return binding.Address, err
}

// SetBusy records the session's turn state from its hooks. Unknown sessions
// are ignored; SessionStart registers them.
func (d *Driver) SetBusy(sessionID string, busy bool) {
	d.mu.Lock()
	s, ok := d.sessions[sessionID]
	if ok {
		delete(d.noWakeHeld, sessionID)
		s.Busy = busy
		s.SeenAt = d.now().UTC()
		_ = d.saveLocked()
	}
	d.mu.Unlock()
	if ok && !busy {
		d.Poke()
	}
}

// Address returns the crew address of a registered session.
func (d *Driver) Address(sessionID string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[sessionID]
	if !ok {
		return "", false
	}
	return s.Address, true
}

// Model is the model a registered session's newest turn used, from its
// transcript, or "".
func (d *Driver) Model(sessionID string) string {
	d.mu.Lock()
	s, ok := d.sessions[sessionID]
	var path string
	if ok {
		path = s.Transcript
		if path == "" {
			path = defaultTranscript(d.cfg.ProjectsDir, s.Cwd, s.SessionID)
		}
	}
	d.mu.Unlock()
	return crewcli.LastModel(path, transcriptModel)
}

// transcriptModel is the model of a Claude Code assistant line, or "".
// Messages Claude Code makes up itself say "<synthetic>" and are skipped.
func transcriptModel(line []byte) string {
	if !bytes.Contains(line, []byte(`"assistant"`)) {
		return ""
	}
	var entry struct {
		Type    string `json:"type"`
		Message struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &entry) != nil || entry.Type != "assistant" || strings.HasPrefix(entry.Message.Model, "<") {
		return ""
	}
	return entry.Message.Model
}

// Sessions lists the sessions this driver has registered.
func (d *Driver) Sessions() []crewcli.SessionInfo {
	out := []crewcli.SessionInfo{}
	for _, s := range d.snapshot() {
		state := d.availability(s)
		if state == "inactive" {
			state = "exited"
		}
		out = append(out, crewcli.SessionInfo{Address: s.Address, Runtime: "claude-code", NativeID: s.SessionID, Cwd: s.Cwd, State: state, SeenAt: s.SeenAt})
	}
	return out
}

// Send submits a message from a registered session's own address. The policy
// defaults to next_step. The operation ID makes retries of one send idempotent.
func (d *Driver) Send(ctx context.Context, request crewcli.SendRequest) (crewcli.SendResult, error) {
	from, ok := d.Address(request.From)
	if !ok {
		return crewcli.SendResult{}, fmt.Errorf("session %s is not registered with crew-claude; it registers when it starts or resumes", request.From)
	}
	if request.To == "" || strings.TrimSpace(request.Body) == "" || request.OperationID == "" {
		return crewcli.SendResult{}, errors.New("to, body and operation_id are required")
	}
	submitted, err := d.fabric.Submit(ctx, request.FabricMessage(d.cfg.AdapterID, d.leaseToken(), from))
	if err != nil {
		return crewcli.SendResult{}, err
	}
	return crewcli.SendResult{MessageID: submitted.Message.MessageID, From: submitted.Message.SenderAddress, To: request.To, Replayed: submitted.Replayed}, nil
}

// SeatWrite makes a seat write for a registered session: take, leave,
// relieve, retire, or setting a charter or handoff.
func (d *Driver) SeatWrite(ctx context.Context, request crewcli.SeatRequest) (json.RawMessage, error) {
	from, ok := d.Address(request.From)
	if !ok {
		return nil, fmt.Errorf("session %s is not registered with crew-claude; it registers when it starts or resumes", request.From)
	}
	body, err := crewcli.SeatWriteRequest(request, d.cfg.AdapterID, d.leaseToken(), from)
	if err != nil {
		return nil, err
	}
	result, err := d.fabric.SeatWrite(ctx, request.Write, request.Seat, body)
	if err == nil {
		// A seat just taken may have mail waiting.
		d.Poke()
	}
	return result, err
}

// HeldSeats lists the seats a session holds, as the last pass read them.
func (d *Driver) HeldSeats(address string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []string{}
	for _, r := range d.seats[address] {
		out = append(out, r.Seat)
	}
	return out
}

// refreshSeats reads which seats this driver's sessions hold. A failed read
// keeps the last answer: seat mail then waits a pass, and the claim fences a
// seat that changed hands.
func (d *Driver) refreshSeats(ctx context.Context) {
	seats, err := fabricclient.HeldSeats(ctx, d.fabric, d.cfg.AdapterID)
	if err != nil {
		d.log.Warn("list held seats", "error", err)
		return
	}
	d.mu.Lock()
	d.seats = seats
	d.mu.Unlock()
}

// route is one fabric queue a session takes mail from: its own address, or a
// seat it holds.
type route struct {
	Address    string
	Generation int64
}

func (d *Driver) routes(s Session) []route {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []route{{s.Address, s.Generation}}
	for _, r := range d.seats[s.Address] {
		out = append(out, route{r.Seat, r.Generation})
	}
	return out
}

// inactiveEvery is how many passes a session whose process is gone waits
// between claims. Such a session cannot be woken, so a claim only settles a
// head it was dispatched before exiting, and a driver remembers every session
// it ever saw: claiming each one on every pass kept crew-messaging at 15-20%
// CPU (2026-12-14). A session that comes back is claimed on every pass again.
const inactiveEvery = 150

// skipInactive reports whether this pass leaves a session alone. A session is
// claimed on the first pass that finds it gone, which settles whatever was in
// flight when it exited, and then only every inactiveEvery passes. The pump
// holds pumpMu.
func (d *Driver) skipInactive(id string, inactive bool) bool {
	if !inactive {
		delete(d.goneSince, id)
		return false
	}
	if d.goneSince == nil {
		d.goneSince = map[string]int{}
	}
	since, seen := d.goneSince[id]
	if !seen {
		d.goneSince[id] = d.passes
		return false
	}
	return (d.passes-since)%inactiveEvery != 0
}

// Poke asks the run loop for an immediate delivery pass.
func (d *Driver) Poke() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Run renews the lease and delivers pending work until ctx ends.
func (d *Driver) Run(ctx context.Context, interval time.Duration) error {
	renew := time.NewTicker(d.cfg.LeaseDuration / 3)
	defer renew.Stop()
	pump := time.NewTicker(interval)
	defer pump.Stop()
	for {
		d.Pump(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-renew.C:
			if err := d.renew(ctx); err != nil {
				d.log.Warn("lease renewal failed", "error", err)
			}
		case <-pump.C:
		case <-d.wake:
		}
	}
}

func (d *Driver) renew(ctx context.Context) error {
	lease, err := d.fabric.Renew(ctx, d.cfg.AdapterID, d.leaseToken(), d.cfg.LeaseDuration)
	if err != nil {
		// A lost lease (expired or fenced) is taken again; queued claims of the
		// old instance return to the queue on their own.
		lease, err = d.fabric.Register(ctx, d.cfg.AdapterID, d.cfg.InstanceID, d.cfg.LeaseDuration)
		if err != nil {
			return err
		}
	}
	d.mu.Lock()
	d.lease = lease
	d.mu.Unlock()
	return nil
}

// Pump makes one delivery pass over every registered session, draining each
// session's eligible work in order. Each delivery reads the session's turn
// state afresh, since a hook can change it in the middle of a pass.
func (d *Driver) Pump(ctx context.Context) {
	d.pumpMu.Lock()
	defer d.pumpMu.Unlock()
	d.passes++
	d.refreshSeats(ctx)
	d.settleSeatDispatches(ctx)
	d.settleLate(ctx)
	for _, s := range d.snapshot() {
		if d.skipInactive(s.SessionID, d.availability(s) == "inactive") {
			continue
		}
		for _, r := range d.routes(s) {
			for i := 0; i < 20; i++ {
				delivered, err := d.deliverOne(ctx, s.SessionID, r)
				if err != nil {
					d.log.Warn("delivery pass failed", "session", s.SessionID, "address", r.Address, "error", err)
				}
				if !delivered {
					break
				}
			}
		}
	}
}

func (d *Driver) snapshot() []Session {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Session, 0, len(d.sessions))
	for _, s := range d.sessions {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// session returns the current record of one session. A session that
// registered without a transcript path (or before the driver kept one) gets
// Claude Code's default location.
func (d *Driver) session(sessionID string) (Session, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[sessionID]
	if !ok {
		return Session{}, false
	}
	out := *s
	if out.Transcript == "" {
		out.Transcript = defaultTranscript(d.cfg.ProjectsDir, out.Cwd, out.SessionID)
	}
	return out, true
}

func (d *Driver) availability(s Session) string {
	if _, err := os.Stat(s.Socket); err != nil {
		return "inactive"
	}
	if s.Busy {
		return "busy"
	}
	return "idle"
}

// deliverOne claims and posts at most one message from one of a session's
// routes, or settles the one it posted earlier. It reports whether a message
// went out, so the caller keeps draining.
func (d *Driver) deliverOne(ctx context.Context, sessionID string, r route) (bool, error) {
	s, ok := d.session(sessionID)
	if !ok {
		return false, nil
	}
	token := d.leaseToken()
	now := d.now().UTC()
	d.mu.Lock()
	heldAt, held := d.noWakeHeld[sessionID]
	d.mu.Unlock()
	if held && now.Sub(heldAt) < noWakeHoldFor {
		return false, nil
	}
	claim, err := d.fabric.Claim(ctx, fabricclient.ClaimRequest{AdapterID: d.cfg.AdapterID, LeaseToken: token, OperationID: opID("claim", r.Address, now), RecipientAddress: r.Address, RecipientGeneration: r.Generation, Availability: d.availability(s), ClaimDuration: d.cfg.ClaimDuration.String()})
	if err != nil {
		return false, fmt.Errorf("claim: %w", err)
	}
	if !claim.Claimed || claim.Delivery == nil || claim.Message == nil {
		if claim.Reason == "head_dispatching" && claim.Head != nil {
			// Settling the head lets the next message through in this pass.
			return d.reconcileHead(ctx, s, *claim.Head)
		}
		return false, nil
	}
	delivery := claim.Delivery
	action := claim.DispatchAction
	if action == "" {
		action = delivery.DispatchAction
	}
	release := d.releaser(ctx, token, claim, now)
	if claim.HolderAddress != "" && claim.HolderAddress != s.Address {
		// The seat changed hands since this pass read it.
		return false, release(errors.New("seat " + r.Address + " is now held by " + claim.HolderAddress))
	}
	if policy, _ := normalizePolicy(claim.Message.ActivationPolicy); policy == "no_wake" {
		// Every inbox frame can start a turn: "next" landing during a turn's
		// final, tool-free response starts a new one after Stop. A no_wake
		// message therefore never goes to the socket. It waits in the fabric
		// for the session's next in-turn hook (TurnContext).
		d.mu.Lock()
		d.noWakeHeld[sessionID] = now
		d.mu.Unlock()
		return false, release(errors.New("no_wake waits for an in-turn hook"))
	}
	// Open the socket before recording the dispatch: a session that is gone
	// sends the claim back to the queue instead of leaving it unknown.
	conn, err := d.inbox.Dial(ctx, s.Socket, s.Token)
	if err != nil {
		return false, release(err)
	}
	defer conn.Close()
	// Read the turn state again just before the native side effect: a Stop
	// or UserPromptSubmit hook may have arrived since the claim.
	priority, stale := d.priorityFor(action, claim.Message.ActivationPolicy, sessionID)
	if stale != "" {
		d.log.Info("turn state changed before posting; message stays queued", "session", s.SessionID, "delivery", delivery.DeliveryID, "reason", stale)
		return false, release(errors.New(stale))
	}
	ref := delivery.DeliveryID
	if _, err := d.fabric.Begin(ctx, delivery.DeliveryID, fabricclient.DispatchRequest{AdapterID: d.cfg.AdapterID, LeaseToken: token, OperationID: opID("begin", delivery.DeliveryID, now), ClaimToken: claim.ClaimToken, NativeAttemptRef: ref}); err != nil {
		return false, fmt.Errorf("begin dispatch: %w", err)
	}
	pending := &Dispatch{DeliveryID: delivery.DeliveryID, MessageID: claim.Message.MessageID, MsgID: nativeMessageID(delivery.DeliveryID), Ref: ref, SessionID: s.SessionID, Socket: s.Socket, Transcript: s.Transcript, Offset: fileSize(s.Transcript), PostedAt: now}
	d.mu.Lock()
	d.dispatches[pending.DeliveryID] = pending
	saveErr := d.saveLocked()
	d.mu.Unlock()
	if saveErr != nil {
		d.log.Warn("save driver state", "error", saveErr)
	}
	// Whether or not the write succeeds, the delivery stays dispatching until
	// the transcript settles it: a write that failed may still have arrived,
	// and one that succeeded may still be held or refused by the session.
	if err := conn.Post(pending.MsgID, d.render(ctx, *claim.Message), priority); err != nil {
		d.log.Warn("inbox write failed; settling from the transcript", "session", s.SessionID, "delivery", delivery.DeliveryID, "error", err)
		return false, nil
	}
	d.log.Info("posted", "session", s.SessionID, "address", r.Address, "delivery", delivery.DeliveryID, "action", action, "priority", priority)
	return true, nil
}

// priorityFor picks the inbox priority for a claimed delivery from the
// session's current turn state, or says why the message must wait instead.
//
// "next" is read at the active turn's next step boundary, but it also starts a
// turn on an idle session, and Claude Code has no frame that enters only an
// active turn. So no_wake never reaches the inbox (see deliverOne), and a
// next_turn message goes out only while the session is idle (a "later" frame
// to a busy session would sit in the session's in-memory queue, which an exit
// loses).
func (d *Driver) priorityFor(action, policy, sessionID string) (string, string) {
	s, ok := d.session(sessionID)
	if !ok {
		return "", "session no longer registered"
	}
	policy, _ = normalizePolicy(policy)
	if policy == "no_wake" {
		return "", "no_wake is never posted to the inbox"
	}
	switch action {
	case "deliver_next_step":
		return PriorityNext, ""
	case "deliver_at_idle":
		if s.Busy {
			if policy == "next_step" {
				return PriorityNext, ""
			}
			return "", "next_turn target became busy"
		}
		return PriorityLater, ""
	}
	return "", "unsupported dispatch action " + action
}

func normalizePolicy(policy string) (string, bool) {
	switch policy {
	case "", "next_turn", "wake_when_idle":
		return "next_turn", true
	case "next_step":
		return "next_step", true
	case "no_wake", "never_wake":
		return "no_wake", true
	}
	return policy, false
}

// reconcile settles this driver's dispatching head from the session's
// transcript: delivered once the message is in the conversation,
// outcome_unknown when it is not there within AcceptTimeout, after which
// settleLate goes on looking for it. It never posts again, and reports whether it settled the
// delivery.
// settleSeatDispatches settles this driver's seat mail still in flight,
// against the session each went to. After a seat changes hands, no claim from
// this driver reaches that mail any more (the seat is another session's
// route, perhaps on another driver), and until it settles it blocks the
// seat's queue.
func (d *Driver) settleSeatDispatches(ctx context.Context) {
	dispatches, err := fabricclient.SeatDispatches(ctx, d.fabric, d.cfg.AdapterID)
	if err != nil {
		d.log.Warn("list seat dispatches", "error", err)
	}
	for _, sd := range dispatches {
		if _, err := d.reconcile(ctx, d.sessionAt(sd.Holder, sd.Delivery.DeliveryID), sd.Delivery); err != nil {
			d.log.Warn("settle seat dispatch", "seat", sd.Delivery.RecipientAddress, "delivery", sd.Delivery.DeliveryID, "error", err)
		}
	}
}

// reconcileHead settles a head this driver left dispatching. Seat mail is
// settled against the session it went to, which need not be the session whose
// route found it: the seat may have changed hands since.
func (d *Driver) reconcileHead(ctx context.Context, s Session, head fabricclient.Delivery) (bool, error) {
	if head.ClaimHoldingID == 0 || (head.ClaimOwnerAdapterID != "" && head.ClaimOwnerAdapterID != d.cfg.AdapterID) {
		return d.reconcile(ctx, s, head)
	}
	holder := ""
	d.mu.Lock()
	_, recorded := d.dispatches[head.DeliveryID]
	d.mu.Unlock()
	if !recorded {
		var err error
		if holder, err = fabricclient.HoldingHolder(ctx, d.fabric, head.RecipientAddress, head.ClaimHoldingID); err != nil {
			return false, fmt.Errorf("find the holder of %s: %w", head.DeliveryID, err)
		}
	}
	return d.reconcile(ctx, d.sessionAt(holder, head.DeliveryID), head)
}

// sessionAt is the session a seat dispatch went to: the one its record names,
// else the one bound to holder. A session the driver no longer has comes back
// with what the record kept, or empty, and settles as gone.
func (d *Driver) sessionAt(holder, deliveryID string) Session {
	d.mu.Lock()
	p, recorded := d.dispatches[deliveryID]
	var kept Session
	if recorded {
		kept = Session{SessionID: p.SessionID, Socket: p.Socket, Transcript: p.Transcript}
	}
	d.mu.Unlock()
	if recorded {
		if s, ok := d.session(kept.SessionID); ok {
			return s
		}
		return kept
	}
	for _, s := range d.snapshot() {
		if s.Address == holder {
			out, _ := d.session(s.SessionID)
			return out
		}
	}
	return Session{}
}

func (d *Driver) reconcile(ctx context.Context, s Session, head fabricclient.Delivery) (bool, error) {
	if head.ClaimOwnerAdapterID != "" && head.ClaimOwnerAdapterID != d.cfg.AdapterID {
		return false, nil
	}
	now := d.now().UTC()
	d.mu.Lock()
	pending, ok := d.dispatches[head.DeliveryID]
	if !ok {
		// Posted by an instance that lost its state, or crashed between Begin
		// and saving: look for it from the start of the transcript.
		pending = &Dispatch{DeliveryID: head.DeliveryID, MessageID: head.MessageID, MsgID: nativeMessageID(head.DeliveryID), Ref: head.NativeAttemptRef, SessionID: s.SessionID, Socket: s.Socket, Transcript: s.Transcript, PostedAt: now}
		d.dispatches[head.DeliveryID] = pending
	}
	p := *pending
	d.mu.Unlock()
	if p.Transcript == "" {
		p.Transcript = s.Transcript
	}
	if head.NativeAttemptRef != "" {
		p.Ref = head.NativeAttemptRef
	}
	if !p.Inserted {
		scan, err := scanTranscript(p.Transcript, p.Offset, p.MsgID, crewcli.MessageMarker(p.MessageID))
		if err != nil {
			return false, fmt.Errorf("read transcript %s: %w", p.Transcript, err)
		}
		p.Offset = scan.Offset
		if scan.Inserted {
			// Keep the evidence before acting on it: the offset now points past
			// the line that proved the insertion.
			p.Inserted = true
			if err := d.keepDispatch(p); err != nil {
				d.log.Warn("save driver state", "error", err)
			}
		}
	}
	age := now.Sub(p.PostedAt)
	request := fabricclient.ReconcileRequest{AdapterID: d.cfg.AdapterID, LeaseToken: d.leaseToken(), NativeAttemptRef: p.Ref}
	var outcome string
	var err error
	switch {
	case p.Inserted:
		outcome = "delivered"
		// The same operation ID on every attempt: a retry after a lost
		// response replays the first acknowledgement.
		request.OperationID = "crew-claude/ack/" + p.DeliveryID
		_, err = d.fabric.Acknowledge(ctx, p.DeliveryID, request)
	case age > d.cfg.AcceptTimeout:
		outcome = "outcome_unknown: not in the conversation yet"
	}
	if outcome != "" && !p.Inserted {
		request.OperationID = "crew-claude/unknown/" + p.DeliveryID
		_, err = d.fabric.Unknown(ctx, p.DeliveryID, request)
	}
	var gone *fabricclient.HTTPError
	settled := outcome != "" && err == nil
	if outcome != "" && errors.As(err, &gone) && (gone.Status == 404 || gone.Status == 409) {
		// Already settled elsewhere (for example by fabric maintenance).
		settled, err = true, nil
	}
	if !settled {
		if saveErr := d.keepDispatch(p); saveErr != nil && err == nil {
			err = saveErr
		}
		if err != nil && p.Inserted {
			err = fmt.Errorf("acknowledge %s (kept for retry): %w", p.DeliveryID, err)
		}
		return false, err
	}
	d.mu.Lock()
	if p.Inserted {
		delete(d.dispatches, p.DeliveryID)
	} else if current, ok := d.dispatches[p.DeliveryID]; ok {
		p.Unknown = true
		*current = p
	}
	saveErr := d.saveLocked()
	d.mu.Unlock()
	d.log.Info("settled dispatch", "session", s.SessionID, "delivery", p.DeliveryID, "outcome", outcome, "after", age.Round(time.Millisecond))
	return true, saveErr
}

// settleLate looks again for the messages settled outcome_unknown. A session
// takes a message in only at a step boundary or when its turn ends, which can
// be long after AcceptTimeout, and holding the address that long would keep
// back everything behind it. One that turns up is acknowledged, which corrects
// the record. The search ends after QueuedTimeout, or once the process it was
// posted to has exited, since a session's queue is lost with its process.
func (d *Driver) settleLate(ctx context.Context) {
	d.mu.Lock()
	var late []Dispatch
	for _, p := range d.dispatches {
		if p.Unknown {
			late = append(late, *p)
		}
	}
	d.mu.Unlock()
	for _, p := range late {
		// Read whether the process is there before the transcript, so that a
		// last line it wrote before exiting is still seen.
		_, gone := os.Stat(p.Socket)
		if !p.Inserted {
			scan, err := scanTranscript(p.Transcript, p.Offset, p.MsgID, crewcli.MessageMarker(p.MessageID))
			if err != nil {
				d.log.Warn("read transcript for a late message", "delivery", p.DeliveryID, "error", err)
				continue
			}
			p.Offset, p.Inserted = scan.Offset, scan.Inserted
		}
		age := d.now().UTC().Sub(p.PostedAt)
		done := gone != nil || age > d.cfg.QueuedTimeout
		if p.Inserted {
			_, err := d.fabric.Acknowledge(ctx, p.DeliveryID, fabricclient.ReconcileRequest{AdapterID: d.cfg.AdapterID, LeaseToken: d.leaseToken(), NativeAttemptRef: p.Ref, OperationID: "crew-claude/ack/" + p.DeliveryID})
			var refused *fabricclient.HTTPError
			switch {
			case err == nil:
				done = true
				d.log.Info("message arrived late", "session", p.SessionID, "delivery", p.DeliveryID, "after", age.Round(time.Millisecond))
			case errors.As(err, &refused) && (refused.Status == 404 || refused.Status == 409):
				// Pruned, or a fabric that does not take late proof.
				done = true
				d.log.Info("fabric refused a late acknowledgement", "delivery", p.DeliveryID, "error", err)
			default:
				d.log.Warn("acknowledge a late message (kept for retry)", "delivery", p.DeliveryID, "error", err)
			}
		}
		d.mu.Lock()
		if current, ok := d.dispatches[p.DeliveryID]; ok {
			// Progress alone is not saved: a restart reads a little again.
			*current = p
			if done {
				delete(d.dispatches, p.DeliveryID)
				if err := d.saveLocked(); err != nil {
					d.log.Warn("save driver state", "error", err)
				}
			}
		}
		d.mu.Unlock()
	}
}

// keepDispatch records a dispatch's progress in memory and in the state file.
// A dispatch another pass settled in the meantime stays settled.
func (d *Driver) keepDispatch(p Dispatch) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	current, ok := d.dispatches[p.DeliveryID]
	if !ok {
		return nil
	}
	*current = p
	return d.saveLocked()
}

// releaser returns the claim to the queue. It runs even after the caller's
// context ended, so a hook that gave up does not leave the claim to expire.
func (d *Driver) releaser(ctx context.Context, token string, claim fabricclient.Claim, now time.Time) func(error) error {
	return func(cause error) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := d.fabric.Release(ctx, claim.Delivery.DeliveryID, fabricclient.ClaimTokenRequest{AdapterID: d.cfg.AdapterID, LeaseToken: token, OperationID: opID("release", claim.Delivery.DeliveryID, now), ClaimToken: claim.ClaimToken}); err != nil {
			return fmt.Errorf("release after %v: %w", cause, err)
		}
		return nil
	}
}

// TurnContext is called by a hook that runs only inside an active turn
// (UserPromptSubmit as a turn starts, PostToolUse after each tool call). It
// returns at most one crew message for the hook to hand back as
// additionalContext, which Claude Code adds to that turn and records in the
// transcript; it can never start a turn. This is the only way a no_wake
// message reaches a Claude Code session, and it also carries a next_step
// message it claims. A message already handed out this way is settled from
// the transcript first, so consecutive tool calls drain the address in order.
// An empty result means nothing is pending for an active turn.
func (d *Driver) TurnContext(ctx context.Context, sessionID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, turnContextBudget)
	defer cancel()
	d.mu.Lock()
	s, ok := d.sessions[sessionID]
	var self Session
	if ok {
		delete(d.noWakeHeld, sessionID)
		if !s.Busy {
			s.Busy = true
			s.SeenAt = d.now().UTC()
			_ = d.saveLocked()
		}
		self = *s
	}
	d.mu.Unlock()
	if !ok {
		return "", nil
	}
	for _, r := range d.routes(self) {
		for i := 0; i < 5; i++ {
			text, settled, err := d.turnOne(ctx, sessionID, r)
			if err != nil || text != "" {
				return text, err
			}
			if !settled {
				break
			}
		}
	}
	return "", nil
}

// turnOne claims the head for an active turn and returns its text, or settles
// a head already handed out (settled reports that, so the caller looks again).
func (d *Driver) turnOne(ctx context.Context, sessionID string, r route) (string, bool, error) {
	s, ok := d.session(sessionID)
	if !ok {
		return "", false, nil
	}
	token := d.leaseToken()
	now := d.now().UTC()
	claim, err := d.fabric.Claim(ctx, fabricclient.ClaimRequest{AdapterID: d.cfg.AdapterID, LeaseToken: token, OperationID: opID("claim", r.Address, now), RecipientAddress: r.Address, RecipientGeneration: r.Generation, Availability: "busy", ClaimDuration: d.cfg.ClaimDuration.String()})
	if err != nil {
		return "", false, fmt.Errorf("claim: %w", err)
	}
	if !claim.Claimed || claim.Delivery == nil || claim.Message == nil {
		if claim.Reason == "head_dispatching" && claim.Head != nil {
			settled, err := d.reconcileHead(ctx, s, *claim.Head)
			return "", settled, err
		}
		return "", false, nil
	}
	delivery := claim.Delivery
	action := claim.DispatchAction
	if action == "" {
		action = delivery.DispatchAction
	}
	release := d.releaser(ctx, token, claim, now)
	if claim.HolderAddress != "" && claim.HolderAddress != s.Address {
		return "", false, release(errors.New("seat " + r.Address + " is now held by " + claim.HolderAddress))
	}
	if action != "deliver_next_step" {
		return "", false, release(errors.New("unexpected dispatch action " + action + " for an active turn"))
	}
	text := d.render(ctx, *claim.Message)
	if ctx.Err() != nil {
		// The hook has given up waiting: nothing would reach the turn.
		return "", false, release(ctx.Err())
	}
	ref := delivery.DeliveryID
	if _, err := d.fabric.Begin(ctx, delivery.DeliveryID, fabricclient.DispatchRequest{AdapterID: d.cfg.AdapterID, LeaseToken: token, OperationID: opID("begin", delivery.DeliveryID, now), ClaimToken: claim.ClaimToken, NativeAttemptRef: ref}); err != nil {
		return "", false, fmt.Errorf("begin dispatch: %w", err)
	}
	// From here the delivery stays dispatching until the transcript shows the
	// hook's context. A hook output that never lands becomes outcome_unknown
	// after AcceptTimeout and is never handed out again.
	pending := &Dispatch{DeliveryID: delivery.DeliveryID, MessageID: claim.Message.MessageID, MsgID: nativeMessageID(delivery.DeliveryID), Ref: ref, SessionID: s.SessionID, Socket: s.Socket, Transcript: s.Transcript, Offset: fileSize(s.Transcript), Via: "hook", PostedAt: now}
	d.mu.Lock()
	d.dispatches[pending.DeliveryID] = pending
	saveErr := d.saveLocked()
	d.mu.Unlock()
	if saveErr != nil {
		d.log.Warn("save driver state", "error", saveErr)
	}
	d.log.Info("handed to the active turn through a hook", "session", s.SessionID, "address", r.Address, "delivery", delivery.DeliveryID, "policy", claim.Message.ActivationPolicy)
	return text, false, nil
}

// render is the text the session reads, naming the sender when Lookup knows it.
func (d *Driver) render(ctx context.Context, m fabricclient.Message) string {
	return crewcli.RenderFabricMessage(ctx, m, "crew-claude", d.Lookup)
}

// nativeMessageID derives the UUID-shaped msg_id the inbox records (it ignores
// any other shape) from the fabric delivery ID, so a redelivery of the same
// delivery carries the same native ID.
func nativeMessageID(deliveryID string) string {
	sum := sha256.Sum256([]byte("crew-claude/" + deliveryID))
	sum[6] = sum[6]&0x0f | 0x50
	sum[8] = sum[8]&0x3f | 0x80
	h := hex.EncodeToString(sum[:16])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

var opSeq atomic.Int64

// opID names one fabric operation attempt. The sequence keeps two attempts
// in the same clock tick apart.
func opID(kind, subject string, now time.Time) string {
	return fmt.Sprintf("crew-claude/%s/%s/%d-%d", kind, subject, now.UnixNano(), opSeq.Add(1))
}

func (d *Driver) load() error {
	if d.cfg.StatePath == "" {
		return nil
	}
	data, err := os.ReadFile(d.cfg.StatePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read driver state: %w", err)
	}
	var stored struct {
		Sessions   []*Session  `json:"sessions"`
		Dispatches []*Dispatch `json:"dispatches"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return fmt.Errorf("parse driver state: %w", err)
	}
	for _, s := range stored.Sessions {
		d.sessions[s.SessionID] = s
	}
	for _, p := range stored.Dispatches {
		d.dispatches[p.DeliveryID] = p
	}
	return nil
}

func (d *Driver) saveLocked() error {
	if d.cfg.StatePath == "" {
		return nil
	}
	list := make([]*Session, 0, len(d.sessions))
	for _, s := range d.sessions {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].SessionID < list[j].SessionID })
	pending := make([]*Dispatch, 0, len(d.dispatches))
	for _, p := range d.dispatches {
		pending = append(pending, p)
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].DeliveryID < pending[j].DeliveryID })
	data, err := json.MarshalIndent(struct {
		Sessions   []*Session  `json:"sessions"`
		Dispatches []*Dispatch `json:"dispatches"`
	}{list, pending}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.cfg.StatePath), 0o700); err != nil {
		return err
	}
	tmp := d.cfg.StatePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, d.cfg.StatePath)
}

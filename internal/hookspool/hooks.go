package hookspool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"crew-services/internal/crewcli"
)

// HookInput is what a runtime gives a hook on stdin, in Claude Code's form.
type HookInput struct {
	SessionID      string `json:"session_id"`
	HookEventName  string `json:"hook_event_name"`
	Cwd            string `json:"cwd"`
	Model          string `json:"model"`
	AgentType      string `json:"agent_type"`
	Source         string `json:"source"`
	StopHookActive bool   `json:"stop_hook_active"`
}

// HTTPClient is the hook's loopback client (an *http.Client).
type HTTPClient = *http.Client

// Hooks runs a driver's hooks.
type Hooks struct {
	// Dir is the driver's directory, DriverURL its loopback API and
	// FabricURL the fabric (for the seats a session holds).
	Dir, DriverURL, FabricURL string
	Now                       func() time.Time
	// Client makes the hook's loopback calls; it carries the hook's budget.
	Client HTTPClient
	// Intro is the session's crew introduction from its address, the seats
	// it holds and the person it works for.
	Intro func(address string, seats []string, person string) string
}

// Run answers one hook event: "session-start", "prompt", "post-tool" or
// "stop". It returns what the hook prints, or nil for nothing. It never
// fails: a hook must not break the session.
func (h Hooks) Run(ctx context.Context, event string, in HookInput) []byte {
	if in.SessionID == "" || !ValidSession(in.SessionID) {
		return nil
	}
	switch event {
	case "session-start":
		h.record(in)
		return output("SessionStart", h.intro(ctx, in.SessionID))
	case "prompt":
		_, known := (&Spool{Dir: h.Dir}).Session(in.SessionID)
		h.record(in)
		var parts []string
		if !known {
			// A session from before the hooks were installed, or one whose
			// SessionStart could not reach the driver.
			parts = append(parts, h.intro(ctx, in.SessionID))
		}
		parts = append(parts, texts(Take(h.Dir, in.SessionID, KindNextTurn, KindNextStep, KindNoWake))...)
		return output("UserPromptSubmit", join(parts))
	case "post-tool":
		if _, known := (&Spool{Dir: h.Dir}).Session(in.SessionID); !known {
			return nil
		}
		return output("PostToolUse", join(texts(Take(h.Dir, in.SessionID, KindNextStep, KindNoWake))))
	case "stop":
		if _, known := (&Spool{Dir: h.Dir}).Session(in.SessionID); !known {
			return nil
		}
		text := join(texts(Take(h.Dir, in.SessionID, KindNextTurn, KindNextStep)))
		if text == "" {
			return nil
		}
		// The runtime continues after a Stop hook that blocks, with the
		// reason added to the conversation.
		data, _ := json.Marshal(map[string]string{"decision": "block", "reason": text})
		return data
	}
	return nil
}

func (h Hooks) record(in HookInput) {
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	_ = Record(h.Dir, SessionRecord{SessionID: in.SessionID, Cwd: in.Cwd, Model: in.Model, AgentType: in.AgentType}, now())
}

// intro is what a session is told when it starts: its crew address, the
// board and seats, and who it works for. It is "" when the driver cannot be
// reached, so the session is told nothing rather than something wrong.
func (h Hooks) intro(ctx context.Context, session string) string {
	address := h.address(ctx, session)
	if address == "" {
		return ""
	}
	var seats []string
	if h.FabricURL != "" {
		seats = crewcli.SeatsByHolder(ctx, h.FabricURL)[address]
	}
	if h.Intro == nil {
		return ""
	}
	return h.Intro(address, seats, crewcli.PersonFor(session))
}

// SessionContext is the crew introduction of a session whose mail arrives
// through hooks: command is its driver command ("crew-zcode") and runtime the
// runtime's name ("ZCode").
func SessionContext(command, runtime, address string, seats []string, person string) string {
	text := fmt.Sprintf("Your crew messaging address is %s. Crew services (for example crew-review, when a review check gate fails) send messages to this session there; pass it as notify_address where a tool accepts one. Send crew messages and list sessions with `%s send` and `%s who`. Crew messages reach this session through its hooks: at its next prompt, between tool calls while it works, or right after a turn ends; nothing can start a turn in an idle %s session.", address, command, command, runtime)
	return text + crewcli.BoardContext(command) + crewcli.SeatContext(command, seats) + crewcli.PersonContext(person)
}

func (h Hooks) address(ctx context.Context, session string) string {
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(h.DriverURL, "/")+"/v1/sessions/"+url.PathEscape(session)+"/address", nil)
	if err != nil {
		return ""
	}
	response, err := client.Do(request)
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	var out struct {
		Address string `json:"address"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&out) != nil {
		return ""
	}
	return out.Address
}

func texts(mail []Spooled) []string {
	var out []string
	for _, m := range mail {
		out = append(out, strings.TrimSpace(m.Text))
	}
	return out
}

func join(parts []string) string {
	var kept []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

// output is a hook answer that adds text to the conversation.
func output(event, text string) []byte {
	if text == "" {
		return nil
	}
	data, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]string{"hookEventName": event, "additionalContext": text}})
	return data
}

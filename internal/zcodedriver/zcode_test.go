package zcodedriver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"crew-services/internal/dshdriver"
	"crew-services/internal/zcodedriver"
)

const sess = "sess_0f8c1b8e-1d1f-4d7e-9a43-1b1e2b3c4d5e"

func setup(t *testing.T) (string, *zcodedriver.ZCode, zcodedriver.Hooks, *int) {
	t.Helper()
	dir := t.TempDir()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	z, err := zcodedriver.New(dir, 30*24*time.Hour, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	asked := new(int)
	driver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sessions/"+sess+"/address" {
			http.NotFound(w, r)
			return
		}
		*asked++
		// The driver registers the session from its record, as dshdriver's
		// Address does through List.
		if _, ok := z.Session(sess); !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"address": "s/zzzz"})
	}))
	t.Cleanup(driver.Close)
	return dir, z, zcodedriver.Hooks{Dir: dir, DriverURL: driver.URL, Now: func() time.Time { return now }}, asked
}

func context_(t *testing.T, out []byte) (string, string) {
	t.Helper()
	if len(out) == 0 {
		return "", ""
	}
	var v struct {
		HookSpecificOutput struct{ HookEventName, AdditionalContext string }
		Decision, Reason   string
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("hook printed %s: %v", out, err)
	}
	if v.Decision != "" {
		return "Stop:" + v.Decision, v.Reason
	}
	return v.HookSpecificOutput.HookEventName, v.HookSpecificOutput.AdditionalContext
}

func TestSessionStartRegistersAndIntroduces(t *testing.T) {
	_, z, hooks, _ := setup(t)
	ctx := context.Background()
	event, text := context_(t, hooks.Run(ctx, "session-start", zcodedriver.HookInput{SessionID: sess, Cwd: `C:\dev\x`, Model: "zai/glm-5.1", AgentType: "zcode", Source: "startup"}))
	if event != "SessionStart" || !strings.Contains(text, "s/zzzz") || !strings.Contains(text, "crew-zcode board") {
		t.Fatalf("%s %q", event, text)
	}
	list, _ := z.List(ctx)
	if len(list) != 1 || list[0].SessionID != sess || list[0].Cwd != `C:\dev\x` || !list[0].Running {
		t.Fatalf("%+v", list)
	}
	events, _ := z.Events(ctx, sess, 1)
	if len(events) != 1 || !strings.Contains(string(events[0].Data), `"glm-5.1"`) {
		t.Fatalf("model event %+v", events)
	}
}

func TestMailIsHandedInByTheRightHook(t *testing.T) {
	_, z, hooks, _ := setup(t)
	ctx := context.Background()
	hooks.Run(ctx, "session-start", zcodedriver.HookInput{SessionID: sess})
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(z.Prompt(ctx, dshdriver.PromptRequest{SessionID: sess, RequestID: "r1", Mode: "queue", Text: "TURN"}))
	must(z.Prompt(ctx, dshdriver.PromptRequest{SessionID: sess, RequestID: "r2", Mode: "steer", Text: "STEP"}))
	must(z.Inject(ctx, dshdriver.PromptRequest{SessionID: sess, RequestID: "r3", Text: "QUIET"}))
	// A repeat of a spooled request is not spooled twice.
	must(z.Prompt(ctx, dshdriver.PromptRequest{SessionID: sess, RequestID: "r1", Mode: "queue", Text: "TURN"}))
	state, _ := z.State(ctx, sess)
	if len(state.Queue) != 3 || !state.Running {
		t.Fatalf("state %+v", state)
	}
	// Inside a turn: next_step and no_wake, never next_turn.
	_, text := context_(t, hooks.Run(ctx, "post-tool", zcodedriver.HookInput{SessionID: sess}))
	if !strings.Contains(text, "STEP") || !strings.Contains(text, "QUIET") || strings.Contains(text, "TURN") {
		t.Fatalf("post-tool %q", text)
	}
	if out := hooks.Run(ctx, "post-tool", zcodedriver.HookInput{SessionID: sess}); out != nil {
		t.Fatalf("mail handed in twice: %s", out)
	}
	// After the turn: next_turn, by continuing.
	event, text := context_(t, hooks.Run(ctx, "stop", zcodedriver.HookInput{SessionID: sess}))
	if event != "Stop:block" || text != "TURN" {
		t.Fatalf("stop %s %q", event, text)
	}
	if out := hooks.Run(ctx, "stop", zcodedriver.HookInput{SessionID: sess}); out != nil {
		t.Fatalf("stop with nothing waiting printed %s", out)
	}
	// no_wake never continues a finished turn; the next prompt takes it.
	must(z.Inject(ctx, dshdriver.PromptRequest{SessionID: sess, RequestID: "r4", Text: "LATER"}))
	if out := hooks.Run(ctx, "stop", zcodedriver.HookInput{SessionID: sess}); out != nil {
		t.Fatalf("no_wake continued a turn: %s", out)
	}
	event, text = context_(t, hooks.Run(ctx, "prompt", zcodedriver.HookInput{SessionID: sess}))
	if event != "UserPromptSubmit" || text != "LATER" {
		t.Fatalf("prompt %s %q", event, text)
	}
}

func TestUnknownSessionsAreLeftAlone(t *testing.T) {
	_, z, hooks, asked := setup(t)
	ctx := context.Background()
	if err := z.Prompt(ctx, dshdriver.PromptRequest{SessionID: sess, RequestID: "r", Text: "x"}); err == nil {
		t.Fatal("mail spooled for a session that never ran a hook")
	}
	// Tool and stop hooks of a session that never started (a subagent's own
	// session, say) register nothing.
	for _, e := range []string{"post-tool", "stop"} {
		if out := hooks.Run(ctx, e, zcodedriver.HookInput{SessionID: sess}); out != nil {
			t.Fatalf("%s printed %s", e, out)
		}
	}
	if list, _ := z.List(ctx); len(list) != 0 || *asked != 0 {
		t.Fatalf("registered %+v", list)
	}
	// A prompt in a session that started before the hooks were installed
	// registers it and introduces it.
	_, text := context_(t, hooks.Run(ctx, "prompt", zcodedriver.HookInput{SessionID: sess}))
	if !strings.Contains(text, "s/zzzz") {
		t.Fatalf("prompt %q", text)
	}
	if out := hooks.Run(ctx, "prompt", zcodedriver.HookInput{SessionID: "../evil"}); out != nil {
		t.Fatal("a bad session id was used")
	}
}

func TestInstallKeepsOtherSettings(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.json")
	before := `{"mcp":{"servers":{"VN":{"type":"http","url":"http://127.0.0.1:1/mcp"}}},"hooks":{"events":{"Stop":[{"hooks":[{"type":"command","command":"echo other"}]}]}}}`
	if err := os.WriteFile(config, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := zcodedriver.InstallHooks(config, `C:\Users\lore\.local\bin\crew-zcode.exe`, false); err != nil {
			t.Fatal(err)
		}
	}
	var got map[string]any
	data, _ := os.ReadFile(config)
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got["mcp"] == nil || !strings.Contains(string(data), `"enabled": true`) {
		t.Fatalf("%s", data)
	}
	stop := got["hooks"].(map[string]any)["events"].(map[string]any)["Stop"].([]any)
	if len(stop) != 2 || !strings.Contains(string(data), "echo other") || strings.Count(string(data), "crew-zcode.exe") != 4 {
		t.Fatalf("hooks %s", data)
	}
	if err := zcodedriver.InstallHooks(config, "crew-zcode", true); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(config)
	if strings.Contains(string(data), "crew-zcode") || !strings.Contains(string(data), "echo other") || !strings.Contains(string(data), "VN") {
		t.Fatalf("after remove %s", data)
	}
}

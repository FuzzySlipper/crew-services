package codexadapter_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"crew-services/internal/codexadapter"
)

func TestSpoolHooksKeepOtherHooksAndReplaceTheirOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	other := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"notify-me","timeout":3}]}],"Stop":[{"hooks":[{"type":"command","command":"C:\\Users\\lore\\.local\\bin\\crew-codex.exe hook session-start"}]}]},"other":1}`
	if err := os.WriteFile(path, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	command := `C:\Users\lore\.local\bin\crew-codex.exe`
	for range 2 {
		if err := codexadapter.InstallSpoolHooks(path, command, false); err != nil {
			t.Fatal(err)
		}
	}
	var got struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string } `json:"hooks"`
		} `json:"hooks"`
		Other int `json:"other"`
	}
	read := func() {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		got.Hooks = nil
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if got.Other != 1 {
		t.Fatalf("other settings lost: %+v", got)
	}
	want := map[string]string{"SessionStart": "session-start", "UserPromptSubmit": "prompt", "PostToolUse": "post-tool", "Stop": "stop"}
	for event, name := range want {
		var ours []string
		for _, g := range got.Hooks[event] {
			for _, h := range g.Hooks {
				if strings.Contains(h.Command, "crew-codex") {
					ours = append(ours, h.Command)
				}
			}
		}
		if len(ours) != 1 || ours[0] != command+" hook spool "+name {
			t.Errorf("%s: crew-codex hooks %v", event, ours)
		}
	}
	if len(got.Hooks["SessionStart"]) != 2 || got.Hooks["SessionStart"][0].Hooks[0].Command != "notify-me" {
		t.Fatalf("the other SessionStart hook: %+v", got.Hooks["SessionStart"])
	}
	if err := codexadapter.InstallSpoolHooks(path, command, true); err != nil {
		t.Fatal(err)
	}
	read()
	if len(got.Hooks) != 1 || len(got.Hooks["SessionStart"]) != 1 {
		t.Fatalf("after remove: %+v", got.Hooks)
	}
}

func TestSpoolContextNamesTheDriverAndItsLimits(t *testing.T) {
	text := codexadapter.SpoolContext("s/0123456789abcdef", []string{"lore.codex"}, "lore")
	for _, want := range []string{"s/0123456789abcdef", "crew-codex send", "nothing can start a turn in an idle Codex Desktop session", "lore.codex", "Lore"} {
		if !strings.Contains(text, want) {
			t.Errorf("introduction lacks %q:\n%s", want, text)
		}
	}
}

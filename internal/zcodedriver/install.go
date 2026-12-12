package zcodedriver

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// hookEvents maps ZCode's hook events to crew-zcode's hook names.
var hookEvents = []struct{ zcode, crew string }{
	{"SessionStart", "session-start"},
	{"UserPromptSubmit", "prompt"},
	{"PostToolUse", "post-tool"},
	{"Stop", "stop"},
}

// InstallHooks adds crew-zcode's hooks to ZCode's user config (config, usually
// ~/.zcode/cli/config.json), running command, and turns hooks on. Every other
// setting, and every hook that is not crew-zcode's, is kept; crew-zcode's own
// hooks are replaced, so running it again changes nothing. remove takes them
// out instead.
func InstallHooks(config, command string, remove bool) error {
	root := map[string]any{}
	data, err := os.ReadFile(config)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("%s is not JSON: %w", config, err)
		}
	}
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	events, _ := hooks["events"].(map[string]any)
	if events == nil {
		events = map[string]any{}
	}
	for _, e := range hookEvents {
		var kept []any
		list, _ := events[e.zcode].([]any)
		for _, group := range list {
			if !isOurs(group) {
				kept = append(kept, group)
			}
		}
		if !remove {
			hook := map[string]any{"type": "process", "command": command, "args": []any{"hook", e.crew}, "timeoutMs": 8000}
			kept = append(kept, map[string]any{"hooks": []any{hook}})
		}
		if len(kept) == 0 {
			delete(events, e.zcode)
		} else {
			events[e.zcode] = kept
		}
	}
	hooks["events"] = events
	if !remove {
		hooks["enabled"] = true
	}
	root["hooks"] = hooks
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		return err
	}
	if len(data) > 0 {
		if err := os.WriteFile(config+".crew-zcode.bak", data, 0o600); err != nil {
			return err
		}
	}
	tmp := config + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, config)
}

// isOurs reports whether a hook group runs crew-zcode.
func isOurs(group any) bool {
	g, _ := group.(map[string]any)
	list, _ := g["hooks"].([]any)
	for _, h := range list {
		hook, _ := h.(map[string]any)
		command, _ := hook["command"].(string)
		if strings.Contains(strings.ToLower(filepath.Base(strings.ReplaceAll(command, `\`, "/"))), "crew-zcode") {
			return true
		}
	}
	return false
}

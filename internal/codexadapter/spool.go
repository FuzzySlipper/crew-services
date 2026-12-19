package codexadapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"crew-services/internal/hookspool"
)

// crew-codex's hooks mode is for a Codex with no shared app-server daemon to
// attach to: Codex Desktop on Windows runs its own private app-server, a child
// of the app, with no control socket. There crew-codex runs over a spool
// (package hookspool) and each thread's own Codex hooks hand its mail in, at
// its next prompt, between tool calls while it works, or right after a turn
// ends. Nothing can start a turn in an idle thread.

// SpoolContext is a hooks-mode thread's crew introduction.
func SpoolContext(address string, seats []string, person string) string {
	return hookspool.SessionContext("crew-codex", "Codex Desktop", address, seats, person)
}

// spoolEvents maps Codex's hook events to crew-codex's hooks-mode hooks.
var spoolEvents = []struct{ codex, crew string }{
	{"SessionStart", "session-start"},
	{"UserPromptSubmit", "prompt"},
	{"PostToolUse", "post-tool"},
	{"Stop", "stop"},
}

// InstallSpoolHooks adds the hooks-mode hooks to Codex's hooks file (path,
// usually ~/.codex/hooks.json), running command. Every hook that is not
// crew-codex's is kept, and crew-codex's own are replaced, so running it
// again changes nothing; remove takes them out instead. Codex holds a new or
// changed hook back until a person reviews it in Codex.
func InstallSpoolHooks(path, command string, remove bool) error {
	root := map[string]any{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("%s is not JSON: %w", path, err)
		}
	}
	hooks, _ := root["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for event, value := range hooks {
		list, _ := value.([]any)
		var kept []any
		for _, group := range list {
			if !isCrewCodexHook(group) {
				kept = append(kept, group)
			}
		}
		if len(kept) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = kept
		}
	}
	if !remove {
		for _, e := range spoolEvents {
			hook := map[string]any{"type": "command", "command": command + " hook spool " + e.crew, "timeout": 8}
			list, _ := hooks[e.codex].([]any)
			hooks[e.codex] = append(list, map[string]any{"hooks": []any{hook}})
		}
	}
	root["hooks"] = hooks
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if len(data) > 0 {
		if err := os.WriteFile(path+".crew-codex.bak", data, 0o600); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// isCrewCodexHook reports whether a hook group runs crew-codex.
func isCrewCodexHook(group any) bool {
	g, _ := group.(map[string]any)
	list, _ := g["hooks"].([]any)
	for _, h := range list {
		hook, _ := h.(map[string]any)
		command, _ := hook["command"].(string)
		command = strings.ToLower(strings.ReplaceAll(command, `\`, "/"))
		if strings.Contains(command, "crew-codex") && strings.Contains(command, " hook ") {
			return true
		}
	}
	return false
}

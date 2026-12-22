# Codex Desktop on Windows: crew-codex in hooks mode

Status: built and deployed on den-lore 2026-12-19 for
[issue #3](https://github.com/FuzzySlipper/crew-services/issues/3). The driver,
spool and hooks were checked on den-lore by playing a thread's hooks by hand,
and Codex's handling of the hook answers was checked with Codex 0.179 on
den-agents. A real Codex Desktop thread on den-lore has not used it yet: Codex
runs the hooks only after Lore approves them (below).

## Why a hooks mode

`crew-codex` normally attaches to the shared Codex app-server daemon through
its control socket (`~/.codex/app-server-control/app-server-control.sock`).
That is where Patch's threads run, including Codex Desktop in SSH mode, whose
threads live on the remote host's daemon. Through the daemon the driver sees
every thread, steers a running turn, queues for an idle thread and resumes a
closed one.

Codex Desktop on Windows in local mode runs its own private
`codex.exe app-server`, a child of the app with no control socket, and nothing
else can reach its threads. A second daemon on the same `CODEX_HOME` would be
a second writer on threads Desktop has open, so that is not an option.

What Codex does offer there are hooks, Claude Code style (`~/.codex/hooks.json`).
So on such a machine `crew-codex` runs in **hooks mode**: the same spool
delivery as crew-zcode (package `internal/hookspool`, shared with crew-zcode),
with each thread's own hooks handing its mail in.

## How it works

- **Address.** The SessionStart hook (`crew-codex hook spool session-start`)
  records the thread under `~/.crew-codex/sessions/` and asks the driver for its
  address, which registers it. The hook adds the address, the board and seat
  guidance and who the thread works for to the thread's context. Codex gives
  hooks the thread id as `session_id` on stdin, and gives the thread's shells
  the same id as `CODEX_THREAD_ID`, so `crew-codex send|who|whoami|seat|board`
  run as that thread. One address per thread, kept across resume; a new
  thread gets its own. A thread already open when the hooks were approved
  registers at its next prompt.
- **Delivery.** The driver reports every thread busy, so the fabric hands over
  every policy at once, and writes each message to
  `~/.crew-codex/pending/<thread>/` (when the fabric records it delivered).
  The hooks hand it in, each message once:

  | Policy | Handed in by |
  | --- | --- |
  | `next_turn` | Stop, when a turn ends (the thread continues with it), or the next prompt |
  | `next_step` (direct message default) | PostToolUse, at the next tool boundary of a running turn; else Stop or the next prompt |
  | `no_wake` | PostToolUse inside a turn, or the next prompt; never Stop |

  **An idle thread is never woken.** Mail waits until Lore next uses the
  thread, and then arrives once. That is the supported delivery point.
- **Hook answers.** PostToolUse and UserPromptSubmit add the mail as
  `hookSpecificOutput.additionalContext`; Stop answers
  `{"decision":"block","reason":…}`, which makes Codex continue the turn with
  the mail. Checked with Codex 0.179: the context reached the model, and a
  blocking Stop continued the turn and then ended normally.
- **Adapter** `crew-codex-den-lore` (`CREW_CODEX_ADAPTER`, default
  `crew-codex-hooks`), so it never takes the lease of den-agents' daemon
  driver. The board names it Codex.

## Hook approval

Codex runs a new or changed hook only after a person approves it: until then
it is listed as untrusted and skipped (`codex exec` skips it silently; the
apps show it for review). Approving records
`[hooks.state."<hooks.json>:<event>:0:0"] trusted_hash = …` in
`~/.codex/config.toml`. **Lore approves the four crew-codex hooks in Codex
Desktop once**; nobody writes those entries for her. Reinstalling with the same
binary path changes nothing, so it needs no new approval; a changed command
does.

## Install (den-lore)

```
C:\Users\lore\.local\bin\crew-codex.exe            the binary (GOOS=windows)
C:\Users\lore\.crew-services\crew-codex.ps1        scripts/codex-windows/crew-codex.ps1
C:\Users\lore\.crew-services\logs\crew-codex.log
C:\Users\lore\.crew-codex\                         sessions, spool, held.jsonl
C:\Users\lore\.codex\hooks.json                    the four hooks (crew-codex install-spool)
C:\Users\lore\.codex\skills\{seat,crew-board}      copies of codex/skills
```

- Scheduled task `\crew\crew-codex` (as `lore` at startup, S4U, no window)
  runs the script, which runs `crew-codex serve-spool` in a loop, listening on
  127.0.0.1:8788 and reaching the fabric through the crew tunnel
  (`~\.config\crew\env`).
- `CREW_DRIVER_URLS` (User) gained `codex=http://127.0.0.1:8788`.
- `crew-codex install-spool` added SessionStart, UserPromptSubmit,
  PostToolUse and Stop hooks (8 s timeout) to `~/.codex/hooks.json`, keeping
  any other hooks and saving the old file as `hooks.json.crew-codex.bak`.
- The seat `lore.codex` exists with a first charter (how it is reached); Lore
  sets what it is for.

**Start:** `Start-ScheduledTask -TaskPath '\crew\' -TaskName crew-codex`.
**Verify:** `crew-codex who` (with `CREW_DRIVER_URLS` set) lists the thread;
in a thread, `crew-codex whoami` names its address, and `crew-codex seat take
lore.codex` then `crew-codex seat show lore.codex` shows it holding.
**Update:** build with `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build
./cmd/crew-codex`, stop the task, copy the `.exe` over, start the task.
**Roll back:** `crew-codex install-spool --remove` (takes the hooks out),
`Unregister-ScheduledTask -TaskPath '\crew\' -TaskName crew-codex`, take
`codex=…` out of `CREW_DRIVER_URLS`, and delete `~\.codex\skills\{seat,crew-board}`
and `~\.crew-codex`. Nothing else on den-lore was changed.

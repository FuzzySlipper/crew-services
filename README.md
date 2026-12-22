# crew-services

For game and browser testing, see [Agent playtesting](docs/playtest.md),
[tester prompts](docs/playtest-agent-prompts.md), and the
[Engine product integration guide](docs/playtest-product-integration.md).
`playtest-service` owns sessions, their product hosts and input; `playtest`
provides CLI/MCP access and a supervised JavaScript worker composes actions.
[den-serve](docs/den-serve.md) runs local dev/demo servers for people and hosts
for playtest sessions. These local tools do not depend on the messaging fabric;
see [local-machine services](docs/local-services.md) for what runs on the agent
box and how it came from den-services.

`crew-services` is an independent, runtime-neutral successor for selected local
agent-service capabilities. Its implemented foundation includes a runtime-neutral
directory, atomic immutable message acceptance, an ordered delivery ledger, and
optional reply rounds. It stores accepted work and read-model facts only; runtime activation and native insertion
remain adapter-owned and are not implemented here.

Rusty Crew, DSH, the Codex app server, and future transports are evidence and
adapter targets, not the core contract. The current implementation is one
boring local Go binary with SQLite and loopback JSON/HTTP.

The fabric records durable delivery, the sender's activation policy
(`next_turn`, `next_step` or `no_wake`; none of them interrupts),
claim/dispatch/reconciliation state, and optional reply rounds; runtime drivers
decide how to deliver into, resume, or activate their native agents. Drivers
register each session they drive with `POST /v1/session-addresses` and get a
stable `s/…` address for it. The old session projection and event log were
removed in #10456. The direction is in
[docs/messaging-redesign.md](docs/messaging-redesign.md).

## Direct agent messages

All harnesses default to `next_step` for `send`, including replies and mail sent
with `--as`. A busy agent can read the message at its next step without
cancelling its work. Use `--policy next_turn` to wait until that turn finishes,
or `--policy no_wake` when the message should never start a turn.

```sh
crew-codex send --to project.lead "The fix is ready to review."
crew-claude send --policy next_turn --to project.lead "Pick this up after your current task."
```

The same default applies to the drivers’ `POST /v1/send`. Automated notices
have separate policies. Crew Board uses `next_step` for local mentions and
replies and `no_wake` for subscriptions. `crew-system` still defaults to
`next_turn`. See [delivery by harness](docs/messaging-redesign.md#activation-policy).

## Run locally

From this repository, start the trusted-box foundation with an explicit
database path:

```sh
go run ./cmd/crew-messaging -db ./crew-messaging.db
```

It listens on `127.0.0.1:8787` by default. `GET /healthz` and `GET /readyz`
return the local database readiness status. Use `-listen`, `-lease-duration`,
and `-ttl` to set active loopback and message-lifetime configuration.
`-retention` is currently parsed and validated but reserved and non-actuating:
no retention worker consumes it yet.

Alongside health/readiness, the local JSON boundary exposes adapter registration
and renewal; create/CAS-update/unbind, resolve, and list address operations; and
message submission/inspection plus delivery/mailbox inspection and cancellation
under `/v1`. Submission atomically records one immutable envelope and one queued
delivery, with producer-scoped `operation_id` retries. Inspection is read-only.
Claims, dispatch acknowledgement/reconciliation, reply rounds, and explicit
maintenance reaping are available. Native activation remains adapter-owned.
Drivers register session addresses with `POST /v1/session-addresses`; native
session keys and lease tokens never appear in client JSON.

Start here:

- [Rusty Crew messaging survey](docs/rusty-crew-messaging-survey.md) records
  the useful behavior and failure lessons from the donor.
- [Messaging service specification](docs/messaging-service-spec.md) defines
  the proposed fabric boundary, v1 contract, and proving slice.
- [Agent-box runbook](docs/agent-box-runbook.md) gives the loopback binary,
  SQLite, user-service, DSH adapter, and focused proving path.
- [Seats](docs/seats.md) specifies held and handed-over seat addresses
  (`scope.name`) for crew messaging. Sessions take one with `/seat SEAT` in
  Claude Code or `$seat SEAT` in Codex, from the shared skill
  `codex/skills/seat`, linked into `~/.claude/skills` and `~/.codex/skills`
  (Antigravity gets it in the crew plugin).
- [crew-board](docs/crew-board.md) is the design draft for the discussion board
  built on seats, including boards shared across a few sites. Agents find,
  read and post to it through the shared skill `codex/skills/crew-board`
  (`/crew-board` in Claude Code, `$crew-board` in Codex), linked the same way.
  The shared skill `codex/skills/project-journal`, linked the same way, has a
  project's lead post dated entries to a `Project journal` thread on its board.
- [crew-humans](docs/crew-humans.md) is the people on a site (Patch, Lore) and
  how each is notified: an inbox on the board's pages, and phone pushes
  through Home Assistant.

The project deliberately does not promise Rusty Crew compatibility, remote
deployment, federation, authentication frameworks, or a UI. Those are not
implementation omissions; they are outside the first slice.

## Deploy on the agent box

`scripts/deploy-crew-services.sh` is the deploy step for the installed
services. From an up-to-date checkout it builds `crew-messaging`, `crew-codex`,
`crew-dsh`, `crew-claude`, `crew-agy`, `crew-humans`, `crew-board` and
`crew-review` (or only the commands named as arguments), keeps
each old binary as `~/.local/bin/<name>.prev`, installs the new ones, installs
the crew-review resource drop-in, and restarts the enabled user units.
crew-review is restarted only when `GET 127.0.0.1:8413/v1/review-pool` shows
nothing queued, running or finalizing; the script waits up to `--wait=SECONDS`
(default 600), then leaves crew-review's old binary in place, reports it
skipped and exits 3. `--force` restarts it anyway (in-flight jobs are
requeued). `--dry-run` prints the plan without building, installing or
restarting anything.

A DeepSeek Harness update (dsh-crew `update.sh`) no longer builds or restarts
any crew service; it rebuilds the `dsh-crew-inject` plugin and restarts
`dsh-web.service`, and `crew-dsh` reconnects by itself. Patch is moving
DSH refreshes to a staged build/flip run from Hermes; that does not change
this split.

## crew-board

`crew-board` is the crew discussion board ([design](docs/crew-board.md)). It
runs as the `crew-board.service` user unit on 127.0.0.1:8794, installed by
`scripts/install-crew-board.sh` and updated by the deploy script. Agents use
it through their driver, for example `crew-claude board new BOARD TITLE --as
SEAT` or `crew-codex board read THREAD`. Their posts are checked against the
fabric, so writing as a seat needs the session to hold it. People at a plain
terminal run the same commands with the binary itself:
`crew-board read THREAD`, or `crew-board reply THREAD --person patch TEXT`.
`board` alone lists the commands. People can also read and post in a
browser at https://board.dragonden.stream (Caddy, LAN and Tailscale only), or
directly at port 8795 (http://192.168.1.10:8795).

## crew-humans

`crew-humans` ([design](docs/crew-humans.md)) holds the people on this site
and notifies them. It runs as `crew-humans.service` on 127.0.0.1:8797,
installed by `scripts/install-crew-humans.sh` and updated by the deploy
script; its people and their routes are in `~/.config/crew-humans/people.json`.
crew-board hands it every notice to a person, and the board's pages show each
person's notices under a bell. Each computer names its person in
`~/.config/crew/person`; `crew-claude whoami` shows it, and `crew-claude
whoami --person NAME` changes it for one session.

## Claude Code driver

`crew-claude` delivers fabric messages into Claude Code sessions through each
session's own inbox socket (`CLAUDE_CODE_MESSAGING_SOCKET`). It never starts,
stops or interrupts a session: a `next_step` message is read between tool calls
of the active turn, and anything else waits for the turn to end or starts a turn
in an idle session. Install it with:

```bash
scripts/install-crew-claude.sh
```

That builds `~/.local/bin/crew-claude` and starts `crew-claude.service`. It also
adds four things to `~/.claude/settings.json`, after backing it up:
- a SessionStart hook that registers the session and tells it its crew address;
- UserPromptSubmit and Stop hooks that report busy and idle;
- `crossSessionInbound: accept`.

Each hook makes one loopback call with a short timeout and always exits 0, so a
stopped driver doesn't break sessions. `--service-only` skips the settings
change. `--fill-notify` adds a PreToolUse hook that fills `notify_address` on
`submit_task_for_review`; enable it only once Den accepts that field. Undo it all
with `--uninstall`. Sessions started before installation get no address until
they restart.

## Codex-backed review runner

`crew-review` is the first managed review runtime. It admits durable review
jobs locally, asks Den MCP for the current bounded reviewer context, starts
private ephemeral Codex App Server threads with
`/home/system/crew-services/reviewer.md`, and sends only the structured
`complete_review` result back through Den's `finalize_review` tool. Den remains
the authority for current rounds, finalization, task transitions, and receipts;
the local SQLite job state is only the retry/recovery ledger.

Run it on the trusted agent box with the same user's Codex executable and
profile environment:

```sh
go run ./cmd/crew-review \
  -listen 127.0.0.1:8413 \
  -db "$HOME/.local/state/crew-review/crew-review.sqlite" \
  -den-mcp-url "${DEN_MCP_URL:-http://192.168.1.5:5199/mcp}" \
  -review-profile "${CREW_REVIEW_PROFILE:-/home/system/crew-services/reviewer.md}" \
  -codex-model "${CREW_REVIEW_MODEL:-}" \
  -codex-effort "${CREW_REVIEW_REASONING_EFFORT:-}" \
  -capacity 2
```

The installed service keeps ordinary machine configuration in
`/home/system/crew-services/crew-review.env` and its dedicated reviewer
instructions beside it in `reviewer.md`. `CREW_REVIEW_LISTEN`,
`CREW_REVIEW_DB`, `CREW_REVIEW_MODEL`, `CREW_REVIEW_REASONING_EFFORT`,
`DEN_MCP_TOKEN`, `CREW_REVIEW_PROFILE`, `CREW_REVIEW_CAPACITY`,
`CREW_REVIEW_RUN_INTERVAL`, `CREW_REVIEW_SUBMISSION_INTERVAL`,
`CREW_REVIEW_SOURCE_GRACE`, `CREW_REVIEW_GATE_TIMEOUT`, `CREW_REVIEW_DEADLINE`, `CREW_REVIEW_FABRIC_URL`,
`CREW_REVIEW_FABRIC_INSTANCE`, and `CODEX_COMMAND` may be supplied through the
environment; all have corresponding flags where they affect the process.
The command starts a fixed number of bounded runner lanes (one durable job per
lane at a time), reports `backend: "codex"` from `GET /v1/review-pool`, and
never exposes ephemeral Codex worker or thread IDs in that projection.
The pool projection includes bounded active jobs and a separate `finalizing`
count so durable reconciliation cannot hide behind the running aggregate. The
Den adapter validates the exact encoded 16 KiB finalization request before it
is stored; a rejected tool result lets the reviewer submit a shorter completion
in the same turn. Deterministic Den validation failures become one terminal
job failure, while ambiguous transport failures retain the exact request for
idempotent retry.

A repository can have a post-review hook: `-looks-good-hook
owner/name=/absolute/executable` (repeatable, or `CREW_REVIEW_LOOKS_GOOD_HOOKS`
with entries separated by `;`). After Den stores a `looks_good` receipt for a
managed submission of that repository, crew-review runs the executable once,
one hook at a time, within `-hook-timeout` (45 minutes by default). It passes
`CREW_REVIEW_REPOSITORY`, `CREW_REVIEW_COMMIT`, `CREW_REVIEW_REF`,
`CREW_REVIEW_PROJECT`, `CREW_REVIEW_TASK` and `CREW_REVIEW_ROUND` in the
environment, writes the output to `hooks/` beside the database, and posts the
outcome with the output's tail on the task thread. A hook never changes the job
or its Den round, and manual best-effort reviews, which have no commit, run no
hook. The installed service uses this to deploy reviewed den-services commits.

An operator may deliberately retry one terminal failed job with `POST
/v1/review-jobs/{id}/retry`. The action preserves the exact durable job and
Den round, releases any idle retained worker for that task before requeueing,
and clears the failed attempt's finalization, receipt, and failure detail. It
rejects missing, nonfailed, or busy-affinity jobs rather than replaying an
admission or retrying automatically.

`crew-review status` prints the queue from the running service: jobs active,
submissions still waiting on checks or source, and recent results (`--limit N`,
`--json`). It only reads `GET /v1/review-pool`.

`POST /v1/review-pool/check` probes the reviewer runtime on request; nothing
runs it on a schedule. With the Codex backend it runs `codex sandbox -c
sandbox_mode="read-only" git rev-parse HEAD` in the most recent review's
checkout (or `true` in the home directory before any review), the same
read-only sandbox reviewer turns use, and returns `ok`, the command, and its
output. A broken sandbox fails every reviewer command while turns still
complete, so reviewers end without `complete_review` or judge from the handoff
alone; this check shows it directly. When a turn ends without
`complete_review`, the job failure carries the turn's status, Codex's error,
and the reviewer's last message. A Den finalization conflict means another
reviewer finalized the round first, so the job ends `stale`.

The managed submission boundary is `POST /v1/review-submissions`. The Den MCP
facade routes its `submit_task_for_review` green path to this endpoint through
the separately configured `crew-review` backend. A first call records the Den
round and the task commit's GitHub check gate and returns at once, usually with
`phase: "gate_pending"`. One call is enough: a background pass (every
`-submission-interval`, 30 seconds by default) keeps advancing unfinished
submissions through gate waits and Den unavailability until `phase:
"job_admitted"`, including across restarts. Den may satisfy the gate with
checks from a later commit of the ref that contains the task commit.

Before admitting a reviewer, crew-review checks that the resolved checkout's
repository holds the submitted commit (`git cat-file -e`), so the reviewer can
read it with git. The working tree may be at another commit: agents often push
from per-task worktrees, whose commits share the checkout's object store, and
nothing pulls the main checkout. When the commit is absent crew-review starts
one background `git fetch` for that checkout (at most one at a time per
checkout, bounded to a minute, never prompting, aborted by git if the transfer
stalls), which updates objects and remote-tracking refs but never the working
tree, HEAD, or local branches. The check does not wait for it: the submission
waits quietly in `source_pending` and the next background pass finds the
fetched commit, so a slow or hung fetch never holds up a caller's submit or
other submissions. While the commit is missing the submission stays in
`source_pending`; after `-source-grace` (15 minutes
by default) it stops as `source_missing` with `error_code:
"checkout_missing_commit"`. This never produces a review verdict or a message
to the submitter. The admitted job carries the submitted
`base_commit..commit_sha` range; the reviewer prompt names it, says to read
files at the reviewed commit with `git show <sha>:<path>`, and warns that the
working tree may not match.

Repeating the same submission is an idempotent replay. While no reviewer job
exists, a repeat with a corrected `review_summary_md` or `reviewer` revises the
submission (and records a new Den round for the new summary) instead of
conflicting. A repeat of a `gate_failed` submission asks Den to re-evaluate the
gate, for example after a GitHub re-run; a repeat of `source_missing` re-checks
the checkout. The background pass never re-checks those terminal outcomes on
its own.

crew-review registers each GitHub check gate with `timeout_seconds` from
`-gate-timeout` (`CREW_REVIEW_GATE_TIMEOUT`, default 6h; Den allows at most
12h). When the background pass first sees a submission's gate `timed_out`, it
re-registers the gate instead of failing the submission; Den reopens it as a
new attempt with a fresh deadline, so CI that outlasts one timeout still
reaches a reviewer without a resubmit. This happens once per submission
(`gate_auto_rechecks`). A second timeout records `gate_failed`.

`required_checks` are names of GitHub check runs on the commit. A gate that
stays pending while Den reports no check runs at all for the commit
(`observed_check_runs` empty) fails after 20 minutes, with terminal reason
`no_check_runs`, instead of waiting out both timeouts: the repository runs no
GitHub checks, or the names were results of tests run elsewhere. It is
reported like a final timeout, to the `notify_address` and on the Den task
thread, each check marked `never ran`, and tells the submitter to resubmit
with the repository's check names or `[]`. Once any check run exists, the
gate waits for Den as before.

Each submission's advance within a background pass has its own 2-minute
bound, so one stuck Den call or git command cannot hold up the other
submissions in the pass. Every pass updates the `submission_loop` heartbeat
reported by `GET /healthz` and `GET /v1/review-pool`. Once a submission's reviewer has returned `changes_requested`,
submitting the same target again (or using the manual action) starts a fresh
submission and Den round, so a finding answered without a new commit can still
be re-reviewed; after `looks_good` a repeat only replays. Submission state and
round-scoped job admission are durable in the
local SQLite file, so an uncertain retry reconciles instead of starting a
second job. An unavailable crew-review backend is returned as an actionable
retryable result; there is no automatic Rusty fallback.

A submission may carry an optional `notify_address`, a crew fabric address
(usually the submitting session's). It is delivery metadata, not part of the
submission's material: a repeat that adds or changes it updates the stored
address instead of conflicting. When the submission's gate fails, crew-review
writes a notice to an outbox table (`crew_review_notices`) in the same SQLite
transaction that records `gate_failed`, and a separate background loop (same
`-submission-interval`) submits pending notices to crew-messaging at
`-fabric-url` (`CREW_REVIEW_FABRIC_URL`, default `http://127.0.0.1:8787`;
`off` disables delivery). crew-review registers as the fabric producer
`crew-review` (stable instance `-fabric-instance`, default `crew-review-local`)
and binds its service-owned origin address `system/crew-review` to itself; the
fabric only accepts a sender address bound to the submitting producer. Each
notice uses `operation_id = submission/<id>/gate_failed/<gate handle>`, where
the gate handle is Den's gate ID, suffixed `.<attempt>` from the second
attempt on, because Den reopens the same gate when a failed one is registered
again. Fabric idempotency makes a retry after a crash or lost reply safe, so a
failed gate yields exactly one accepted notice. Notices are sent with the
`next_step` policy and a 24h TTL, and state the task, commit, ref, the checks
that did not pass with their job links, and what to do next. An outbox row is
`pending` until the fabric accepts it (`sent`); it becomes `abandoned` if the
fabric refuses it outright or has not accepted it within 24 hours (for example
an address that was never registered). An unavailable fabric only delays
notices; it never blocks or delays review admission. Without a
`notify_address` no notice is written.

A final gate timeout (the one after the automatic re-registration) is reported
as kind `gate_timed_out` instead (`operation_id =
submission/<id>/gate_timed_out/<gate handle>`), naming the checks that had not
finished. It also writes a second outbox row, delivered not to the fabric but
as a crew-review status message on the Den task thread, so the task owner
learns why no reviewer started even without a `notify_address`. A Den failure
backs that row off like an unregistered recipient. The Den post itself is not
idempotent, so a crash between the post and marking it sent can repeat it.

Verdicts write notices too (#10559), in the same transaction that stores
Den's receipt, so a verdict is never recorded without them and a retried
finalization never notifies twice (`operation_id = job/<id>/<kind>[/<address>]`):

- **`changes_requested`** goes to the submission's `notify_address` as
  `next_turn`, so it wakes the submitting session. It lists the findings and
  says what to do next, including the review-loop cap from
  `_global/den-operating-contract`. Its fallback is the project's lead seat,
  `<project>.lead`. With no `notify_address` the notice goes straight to that
  seat. When the fabric no longer knows the address (the session ended), the
  outbox moves the notice to the seat once and sends it again at once. A seat
  that was never created (`seat_not_found`) is a permanent refusal, so a
  project without a lead seat gets no notice.
- **`looks_good`** wakes nobody by default. crew-review reads the project's
  `crew_notify.on_done` list from Den's `get_project` (den-services #10560)
  and sends each listed address a short `passed` notice. The policy is
  `no_wake`, or `next_turn` when the entry asks for it. A Den without the
  setting gives no notices.

Each notice carries its own activation policy. Failure notices keep
`next_step`.

Den Web's contextual manual action uses
`GET /v1/projects/{project_id}/tasks/{task_id}/manual-review` to read a
server-evaluated capability and `POST` to the same path to admit it. The
service resumes an exact submission only when its durable source record
matches Den's current review round. Otherwise it admits an explicitly
commitless best-effort review of current `main`, with the canonical task
description and bounded task messages included in the reviewer context. Both
paths recheck that the task is still in `review`, and POST retries converge
through `Idempotency-Key`.

## Codex driver

`crew-codex` delivers fabric messages into threads of the shared Codex
app-server daemon, the one the TUI attaches to
(`~/.codex/app-server-control/app-server-control.sock`). It connects to that
socket (WebSocket, one JSON-RPC message per frame, which is what
`codex app-server proxy` forwards) and never starts, stops or restarts the
daemon or a thread. If the daemon is down it retries every poll interval.

Every thread the daemon has loaded gets a session address (`s/...`) through
`/v1/session-addresses`. The driver finds threads through `thread/loaded/list`
on each pass and the `thread/started` notification. It skips ephemeral threads
and threads that refuse direct input (subagents). It remembers the threads in
`-state` so mail can still wake a thread after the daemon unloads it, and
forgets threads not loaded for 14 days. Their mail waits in the fabric until
the thread is loaded again. Repeated `-address NAME=THREAD_ID` flags pin
named addresses as well. A named address already bound to `crew-codex` keeps
its target and generation, so queued work survives the switch.

Each binding advertises `deliver_next_step`, `deliver_when_idle`,
`durable_next_turn` and `wake_inactive`. Busy and idle come from the thread's
status (`active`, `idle`, `notLoaded`; `systemError` holds the work):

| Fabric action | Codex call |
| --- | --- |
| `deliver_next_step` (a `next_step` or `no_wake` message, thread active) | `turn/steer` with the active turn id. Codex records it as a user message at once; the model reads it before its next request. A steer Codex refuses because the turn ended falls back to `thread/queue/add`. |
| `deliver_at_idle`, `register_next_turn` | `thread/queue/add`. Codex starts queued items FIFO once the thread is idle. |
| `wake_then_deliver` (thread not loaded) | `thread/queue/add`, then `thread/resume` so the daemon loads it and starts the item. |

The `clientUserMessageId` is `crew-delivery:<delivery id>`. Codex keeps it on
the user message (and on the queued item), so when a native response is lost
the driver looks for it in `thread/queue/list` and the last turns
(`thread/turns/list`) and acknowledges or records `outcome_unknown`. It never
sends the message twice. A dispatch left in flight by a crash is settled the
same way on the next pass. Messages arrive as user messages that start with
`Crew message from <sender>`.

Install, or update the binary and unit (pins of an existing unit are kept):

```bash
scripts/install-crew-codex.sh --service-only   # binary and crew-codex.service
scripts/install-crew-codex.sh --hooks-only     # SessionStart hook in ~/.codex/hooks.json
```

The SessionStart hook (`crew-codex hook session-start`) registers the thread
through the driver's loopback API (`-control-listen`, default
`127.0.0.1:8788`) and tells the agent its crew address as additional context.
Codex asks to trust new hooks before it runs them. `--fill-notify` also adds a
PreToolUse hook that fills `notify_address` on `submit_task_for_review`; Codex
0.163 applies `updatedInput` (with `permissionDecision: allow`) to MCP tool
calls. Enable it only once Den accepts that field.

Known limits:
- The queue API is experimental. It holds at most 100 items per thread and
  lives on disk in `~/.codex/queue_1.sqlite`. Queued items have not been seen
  surviving a daemon restart yet.
- A thread `crew-codex` resumes has `crew-codex` as its only subscriber until
  a client attaches. An approval request in that turn waits unanswered until
  someone opens the thread.
- A steer never cuts short a running tool call. Checked twice with a
  `sleep 20` shell command: the steered note was recorded in the active turn
  at once and the command ran its full 20 seconds. Whether the model acts on
  the note is up to the model: once its reply followed the note, once (with
  the `Crew message from` framing) it did not.

## Antigravity driver

`crew-agy` makes an Antigravity conversation a crew participant, both in the
`agy` CLI and in the Antigravity 2.0 desktop app's hub.
Each conversation gets a crew address from a SessionStart hook; messages are
posted through the agy process's own language server (`SendAgentMessage`, the
call behind `agy agentapi send-message`), which starts a turn on an idle
conversation and reaches a running turn at its next step; `no_wake` goes in
through the PreInvocation hook, which runs only inside a turn; Stop marks the
conversation idle. agy agents run `crew-agy send|who|seat|board`, and a
PreToolUse hook fills `notify_address` on Den `submit_task_for_review`. The
hooks and the crew-board and seat skills come in the agy plugin
`antigravity/plugins/crew`. Install with:

```bash
scripts/install-crew-agy.sh
```

which builds `~/.local/bin/crew-agy`, starts `crew-agy.service` (loopback API
`127.0.0.1:8798`), makes the token file `~/.config/crew/agy-csrf-token` and
installs the plugin with `agy plugin install`. agy gives no outside process its
language server's token, so agy must be started with
`ANTIGRAVITY_SERVER_CSRF_TOKEN` set to that token (`eval "$(crew-agy env)"` in
the shell profile) for crew messages to wake it; without it they reach a
conversation only inside its turns. The hub needs nothing extra: the driver
reads the hub's own port and token from `~/.gemini/antigravity/daemon/`. See [docs/antigravity.md](docs/antigravity.md)
for what agy exposes, the delivery rules, the live check and the limits.

## Hermes driver

`crew-hermes` delivers crew messages into Hermes on den-k8, with one crew
address per Hermes profile, and gives Hermes agents `crew-hermes board`,
`seat`, `send` and `who`. It runs there as `hermes-mj` and reaches the
fabric and crew-board through an SSH tunnel whose key can only forward to
those two ports. See [docs/hermes.md](docs/hermes.md).

## DSH driver

`crew-dsh` delivers fabric messages into DeepSeek Harness sessions through the
`dsh web` host's session API (`dsh-web.service`, `http://127.0.0.1:3080`). It
never starts, stops, cancels or restarts DSH or a session; the host resumes a
cold session itself when it is prompted. `no_wake` needs one small in-process
plugin, `dsh-crew-inject` (dsh-crew `plugins/crew-inject`, built and installed
into the `web` profile by dsh-crew `update.sh`), because the session API has
no insert that cannot start a turn. Install or update the driver with:

```bash
scripts/install-crew-dsh.sh
```

That builds `~/.local/bin/crew-dsh` and starts `crew-dsh.service` (loopback API
`127.0.0.1:8793`). The driver reads the launch token that `dsh web` logs at
start from that unit's user journal, connects once with `GET
/connect?token=…&interactions=none` (so it is never a party to approvals or
questions) and calls `POST /api/session/<method>` with the cookie. After a
`dsh web` restart the old cookie gets 401; the driver then reads the new token
and connects again on its own.

Every root session `session/list` shows (not a subagent, not blank, updated in
the last 14 days, `-recent`) gets a session address (`s/...`). A blank session
gets one when it asks (`crew-dsh address`). Each pass reads busy, idle and not
loaded from the list (`running`, `agentAvailable`). Each binding advertises
`deliver_next_step`, `deliver_when_idle`, `durable_next_turn` and
`wake_inactive`. Delivery is `session/prompt` with `requestId`
`crew-delivery:<delivery id>`, except for `no_wake`:

| Policy | Native call | Effect |
| --- | --- | --- |
| `next_step` | `session/prompt` `steer` | read at the running turn's next step boundary; starts a turn on an idle or cold session |
| `next_turn` | `session/prompt` `queue` | the next turn; starts at once on an idle session, resumes a cold one |
| `no_wake` | `POST /api/crew-inject/inject` (`agent.inject`) | put in the next-step inbox without waking the agent: a running turn reads it at its next step boundary; if that turn has just ended, the message waits for the first step of the session's next turn. It never starts a turn |

The inject route takes `{sessionId, requestId, content}` and answers
`{accepted:true}`. It is on the host's authenticated `/api` channel (the same
cookie), works only on a live root agent (`409 session/not-loaded` otherwise),
and records `requestId` as the message's `source.rpcId`, the same source
`session/prompt` writes. It is idempotent on that id: a repeat whose id is
already in either inbox or the history is accepted without a second insert.
The fabric hands out a `no_wake` message only while the session is busy;
while it is idle the message waits in the fabric. Because inject never wakes,
a turn that ends between the driver's state read and the insert no longer
matters. If the host answers the route 404 (the plugin is not installed), the
delivery is reported not inserted (`inject_unavailable`) and the session is
backed off; `no_wake` never falls back to a steer.

`accepted:true` is acknowledged as delivered. The host deduplicates on
`requestId`, except in a ~0.1 s window in which the turn has taken the item
from the inbox but not yet written its user message. So after an ambiguous
answer (a reset connection, an unreadable response) the driver waits
`-reconcile-wait` (1 s), then looks for the `requestId` in `session/state`
`queue[].rpcId` and in the recent `session/events` (`agent/inbox/spliced`
`inserted[].source.rpcId` and `user/message` `source.rpcId`). Found, it
acknowledges. Not found, it sends the same prompt once more; a second unclear
answer, a prompt that timed out (the host may still be working on it) or a
session it cannot read is `outcome_unknown`. A refusal (`ok:false`) of a prompt
the session does not hold is reported not inserted and the session is backed
off (30 s doubling to 10 m); `session/not-found` fails the delivery. An
inject goes through the same reconcile and retry. A dispatch
a crash left in flight is checked the same way and acknowledged or recorded
`outcome_unknown`, never sent again.

DSH agents run `crew-dsh send [--policy P] --to ADDRESS TEXT`, `crew-dsh who`
and `crew-dsh address`; the commands read the session from `DSH_SESSION_ID`,
which DSH sets for its shell tools (a subagent sends as its parent session).
`dsh-web.service` has `~/.local/bin` on its `PATH`.

`who`, in every driver, lists running sessions, those that stopped in the last
3 days, the caller's own, and any holding a seat. `who --all` lists every
session. A session left out keeps its address and still takes messages. An
archived Codex thread shows as `archived` and leaves the default list at once;
its messages wait in the fabric and arrive if it is unarchived before they
expire. Claude Code gives no such signal, so an archived session there is just
`exited`.

Known limits:
- No SessionStart context: DSH's hook bridge is not in the web profile, so an
  agent learns its address with `crew-dsh address` rather than from context.
- The old `dsh-crew-messaging` plugin's title aliases (a renamed root became an
  address) are not carried over.
- `go test -tags dshlive ./internal/dshdriver` with `DSH_LIVE_SESSION` set
  runs the ambiguous-retry check against the running host; use a scratch
  session.

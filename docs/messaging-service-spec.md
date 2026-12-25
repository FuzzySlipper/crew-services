# Messaging service specification

## Status and intent

This is a proposed v1 contract, not an implementation claim. `crew-services`
will be an independent, runtime-neutral local messaging fabric. The intended
first implementation is one Go module, one binary, SQLite, and JSON/HTTP on a
loopback listener. DSH, Rusty Crew, Codex app-server, and future transports
participate only through adapters.

The design preserves useful cross-session behavior observed in Rusty Crew while
rejecting its incidental topology. An observed donor snapshot may aid research;
it is not a compatibility target or release gate.

## Boundary and vocabulary

The fabric owns stable logical addresses; adapter registration/leases; bindings,
their revisions and semantic generations; immutable messages; mutable delivery
attempts/leases; idempotency; TTL; FIFO ordering; durable wake claims; replies
and rounds; producer provenance; reason codes; diagnostics; and retention.

An adapter owns mapping an opaque binding `target_ref` to its native runtime's
session/thread lifecycle. It performs native activation, resume, pending-work
notification, or safe next-turn insertion; owns native transcript,
model/provider/profile/workspace details; and acknowledges delivery only after
its runtime accepts or inserts the message.

```
Address
  -> Binding(adapter_id, opaque target_ref, generation, capabilities)
  -> native runtime target
```

The address is fabric-owned. `target_ref` is opaque to the fabric. A native
session or thread is never an address and must not appear in core semantics.
A per-session address (`s/<hash>`) is derived from the adapter id and its
native session key; the fabric stores that key as the binding's `target_ref`
but never returns it: registration, resolve and list responses omit
`target_ref` for session addresses, and the owning adapter keeps its own
native mapping. A binding an adapter puts with an explicit `target_ref` (for
example a pinned role address) returns that value, since the adapter chose to
publish it.
Seat addresses (`scope.name`), which a session holds and hands over, are part
of this contract; [Seats](seats.md) specifies them in full, and the rules below
are the ones every other part of this specification relies on:

- A seat has at most one current holding. Take succeeds only on a vacant seat
  (`seat_held` names the holder), and relieve is the only way into a held one;
  it notifies the previous holder from the service origin `fabric/seats`.
- Mail to a seat queues on the seat address under the seat generation and is
  ordered FIFO there like any address. The holder is resolved when an adapter
  claims it (`holder_address` on the claim), so a change of holder carries
  queued mail over instead of failing it. Only retirement advances the seat
  generation, and it fails queued seat mail with `seat_retired`.
- A message sent as a seat has the seat as `sender_address` and seat
  generation, and keeps the real sender in `sender_session`,
  `sender_holding_id` and `sender_charter_version`. Sending as a seat is fenced
  against the current holding (`not_holder`), and replies go to the seat.
- A holding whose session binding or adapter lease is gone is reported stale on
  read; it is never vacated automatically.
- Seat reads (listing, texts, holdings) never claim, wake, or deliver.
The service never calls DSH, Rusty Crew, or Codex directly.

## Core records

### Immutable message envelope

Each accepted message stores one immutable envelope: `operation_id`
(retry/idempotency identity), `message_id` (logical identity), `producer_id`,
sender and recipient address, v1 text body, `correlation_id`, optional
`reply_to_message_id`, `activation_policy`, `created_at`, `expires_at`, and the
sender/recipient binding-generation snapshots.

The sender chooses one of three activation policies. None of them cancels or
interrupts a turn. Agent commands and the drivers’ `POST /v1/send` default to
`next_step`. The lower-level fabric API still uses `next_turn` if a producer
omits `activation_policy`.

| Policy | Target busy | Target idle | Target not running |
| --- | --- | --- | --- |
| `next_turn` (fabric fallback) | delivered as the next turn | delivered as a new turn | woken in the background and delivered if the adapter advertises `wake_inactive`; otherwise queued until the session starts again |
| `next_step` | seen at the active turn's next step boundary | delivered as a new turn | woken in the background and delivered if the adapter advertises `wake_inactive`; otherwise queued until the session starts again |
| `no_wake` | seen at the next step boundary | queued | queued, even if the adapter advertises `wake_inactive` |

An adapter reports which policies it can deliver through its binding
capabilities (`deliver_next_step` for reaching an active turn). A `next_step`
message to an adapter that cannot reach an active turn waits for the next turn:
later than asked, never earlier. The retired v1 names `wake_when_idle` and
`never_wake` are still accepted and stored as `next_turn` and `no_wake`.
Either spelling is the same request for idempotency, including for operations
accepted before the rename, whose stored fingerprints were hashed with the
retired name: an exact retry after the upgrade replays the original record.

`operation_id` and `message_id` have different jobs. Exact retries return the
original result; idempotency is scoped by stable `producer_id`, and reusing its
operation ID with a different request conflicts. An adapter lease proves only
that the current instance may act for that producer; its ephemeral lease token
is not part of the immutable request fingerprint. A reply is a new envelope
with exact `reply_to_message_id`, never a mutation of the original.

### Binding, lease, and generation

Adapters register and renew a lease. A binding maps an address to an adapter,
opaque target reference, capabilities, and semantic generation. Binding writes
use expected revision. Acceptance snapshots the binding generation. A semantic
rebind makes old queued work fail with a reason instead of silently misrouting.
Adapter restart, lease renewal, and claim renewal do not increment the semantic
generation; only intentional target change does.

An adapter submission may name only a sender address currently bound to that
adapter. This is coordination provenance and fencing on a trusted box, not an
authentication claim. Any future operator/system ingress uses an explicit
service-owned origin instead of impersonating an agent address.

### Session projection and event log (removed)

Removed on 2026-10-29 under Den task #10456; migration 9 drops the
`sessions`, `session_events` and `session_event_operation_receipts` tables. The
projection had been frozen since the 2026-10 redesign: its last event was from
2026-09-04, and its only client, the retired dsh-crew `crew-messaging` plugin,
was withdrawn in #10454. The runtimes keep their own session state, and each
driver serves its own `GET /v1/sessions`. Session addresses (`s/…` bindings
registered with `POST /v1/session-addresses`) are unaffected.

### Delivery state machine

A delivery is mutable executable work separate from its message:

```
queued -> claimed -> dispatching -> delivered
claimed -> queued                 (release or lease expiry before dispatch)
queued | claimed -> failed | expired | cancelled
dispatching -> delivered | failed | outcome_unknown
dispatching -> queued             (not inserted: definite native rejection)
outcome_unknown -> delivered      (late proof from the adapter that dispatched it)
```

A claim carries a claim token, lease expiry, attempt count, and terminal reason.
Before making a native side effect, the adapter moves the claim to
`dispatching` and records its stable native attempt/idempotency reference. A
plain `claimed` lease can safely return to `queued`; a lost `dispatching` lease
cannot. It remains fenced for adapter reconciliation and becomes
`outcome_unknown` if the native result cannot be established. Terminal
deliveries are immutable, with one exception: the adapter that dispatched an
`outcome_unknown` delivery may still acknowledge it, with the same native
attempt reference, when it finds proof that the message arrived. It becomes
`delivered` with the reason `native_accepted_late`. `accepted` means envelope plus queued work was stored,
never model processed/read/completed. `delivered` means the adapter reports
native acceptance/insertion. Processed, read, and replied are separate facts.

Only explicit adapter claiming actuates work. Listing, resolving, mailbox
inspection, history, and replay never create, claim, wake, retry, or cancel
delivery work. A `next_turn` delivery never reaches a busy turn; a `next_step`
delivery reaches it only through a `deliver_next_step` dispatch, which the
runtime takes at its next step boundary without cancelling the turn. For
`next_turn` work while the target is busy, the adapter may surface a
runtime-specific pending notification or register a durable next-turn follow-up.
If it cannot do that durably, the fabric delivery remains queued. When the
target reaches an idle boundary, the adapter delivers the message as a new
turn. When the target is not running, `next_turn` and `next_step` work is
claimable as a background wake only by an adapter that advertises
`wake_inactive` (for example Codex thread resume or a DSH cold session); it
resumes the session and delivers the message as its next turn. For an adapter
without `wake_inactive` (for example Claude) the delivery stays queued until
the session starts again.

`no_wake` may be delivered only at the next step boundary of an already active
target; otherwise it remains queued, and it never wakes a session that is not
running, even through an adapter that advertises `wake_inactive`. A crashed
adapter's pre-dispatch claim safely expires back to the queue; a dispatch
already begun must be reconciled. Exact duplicate API retries never create a
second delivery or wake.

This is API idempotency and leased delivery, not exactly-once processing. An
adapter uses `delivery_id` plus a native receipt to reconcile ambiguous native
insertion. If it cannot determine whether the native side effect happened, it
records `outcome_unknown`; it must not blindly redeliver after a lease expires.

`dispatching -> queued` is the one non-terminal way out of dispatching. It is
reported as *not inserted* by the claim-owning adapter instance when the
runtime definitively rejected the native attempt and the adapter has confirmed
the message is not in the runtime (for example Codex refusing a `turn/steer`
because the turn ended). The request carries `adapter_id`, `lease_token`,
`operation_id`, `claim_token`, `native_attempt_ref`, and a short `reason` code;
it is accepted only while the delivery is `dispatching`, from the adapter that
owns the claim under the live lease of the instance that claimed it, with that
claim's token and the attempt reference recorded by begin dispatch. A
replacement instance cannot use it: it did not make the attempt, so it
reconciles through acknowledge or `outcome_unknown` instead. The transition
clears the claim, keeps `attempt_count` (the attempt stays counted) and the
rejected `native_attempt_ref` until the next begin dispatch replaces it, and
leaves `accepted_sequence` unchanged, so the delivery is still its address head
and is claimed again before anything accepted after it, under the usual
eligibility rules (a `no_wake` head waits for the next active turn). Replaying
the same `operation_id` returns the stored result; a different request under
it is an operation conflict. Any doubt about whether the runtime took the
message is `outcome_unknown`, never not-inserted.

Lease and fencing coordinate adapters, not authentication or a security scheme.

### Replies and rounds

Ordinary replies are new, exactly linked messages back to the original sender
address and are not globally limited to one. An optional durable request/reply
round records the initiating message and exact endpoint addresses/message IDs:

```
pending -> replied | expired | cancelled | failed
```

The first valid reverse reply resolves a Round exactly once. Correlation is
helpful metadata, not the sole join key: matching is exact-address and
exact-message based. Creation of a Round, its root message, and root delivery
is one transaction, so a failed send cannot leave an orphan pending Round.

## API direction

Paths are provisional; these operations are semantic commitments:

| Operation | Semantics |
| --- | --- |
| register / renew adapter | Create or renew an adapter lease and capabilities. |
| put / update binding | Create or CAS-update an address binding; semantic target change advances generation. |
| list / resolve addresses | Read bindings/routability without side effects. |
| submit message | Fence the producer and sender binding, resolve the recipient, snapshot both generations, then atomically persist envelope and queued delivery with producer-scoped idempotency. |
| claim deliveries | Adapter-only, optionally long-polling; atomically claim eligible FIFO work with token and lease. |
| begin dispatch | Token-fenced transition recorded immediately before the native side effect, including its stable attempt reference. |
| acknowledge / release / fail / outcome unknown | Token-fenced adapter outcomes; acknowledgement means native acceptance only, and ambiguity is preserved for reconciliation. |
| not inserted | `POST /v1/deliveries/{id}/not-inserted`: the claim-owning instance returns a dispatching delivery to the queue as its address head after a definite native rejection. |
| inspect message / delivery / mailbox | Read-only inspection and history. |
| begin / get / wait / cancel round | Durable request/reply lifecycle; waiting is observational. |
| take / leave / relieve / retire seat | Session-fenced seat holding changes under `/v1/seats/{seat}`; see [Seats](seats.md). |
| set / get seat charter or handoff | One versioned text each, set replaces, optional `expected_version` CAS. |
| list seats / get seat / list holdings | Read-only; open to every caller. |

V1 is a trusted local box: loopback only, no authentication or encryption.
Typed configuration is limited to listen address, SQLite path, and
lease/TTL/retention bounds.

## Storage, transactions, and proving slice

SQLite owns fabric state. Messages are append-only; delivery attempts and facts
are separate rows. Transactions must make submit/idempotency, round-root
creation, claim/fencing, dispatch start, acknowledgement, release, and reaping
atomic. Store a request fingerprint to distinguish exact retry from
operation-ID conflict.

FIFO is per recipient address and accepted binding generation. The oldest
eligible nonterminal delivery is the head; later deliveries cannot be claimed
while that head is queued, claimed, or dispatching. A head that is expired,
cancelled, terminally failed, or `outcome_unknown` is terminalized before the
next becomes eligible. This intentional head-of-line rule makes FIFO meaningful.
A periodic reaper expires TTL-bound work, releases only pre-dispatch stale
claims, and terminalizes unreconciled dispatches as `outcome_unknown` after the
adapter lease is gone. It also applies bounded terminal-record retention.

The first selection suite proves:

1. Two unrelated DSH root sessions bind two addresses.
2. Idempotent send creates one message and queued delivery.
3. `next_turn` sent to a busy target never reaches, cancels, or mutates its active turn; `next_step` reaches it only at a step boundary and never cancels it.
4. A capable adapter surfaces a pending notification or durable next-turn follow-up while busy; otherwise the fabric keeps the delivery queued.
5. At the idle boundary, the adapter FIFO-drains eligible work; a target that is not running is woken in the background only through an adapter that advertises `wake_inactive`, and otherwise its work stays queued.
6. `no_wake` work remains queued while the target is idle or inactive.
7. Delivered occurs only after native acceptance of the message or durable next-turn insertion, never from a notification alone.
8. A correlated reply can schedule the original sender under the same non-interrupting policy.
9. Restart retains queue and bindings.
10. Adapter crash before dispatch safely releases; a crash during dispatch reconciles a native receipt and never blindly redelivers an ambiguous insertion.
11. Semantic binding change fails old queued work.
12. Duplicate retry never duplicates wake.

Unit tests cover state machines, CAS/fencing, TTL, conflict fingerprints, and
read-side non-actuation. The DSH slice needs adapter-visible or live evidence
for native activation/insertion; service-only tests cannot prove that boundary.

## Non-goals and donor comparison

V1 excludes attachments, groups, streaming, public federation, public-web
crypto, authentication frameworks, Postgres, multi-module/platform layers,
plugin work, and UI work. Future work may add Crew/Codex adapters, a DSH-Crew
roundtrip, and an ANP gateway without changing core ownership.

| Donor | Preserve/adapt | Reject |
| --- | --- | --- |
| Rusty Crew | Durable identity-bound deliveries, provenance, TTL, queueing, route revisions, native activation outcomes, reply links. | Crates, direct-brain/runtime concepts, bus topology, mixed queues, managed review, schema history. |
| Den services | Typed Handler -> Service -> Store, constructor injection/clock, immutable messages plus separate receipts, atomic claims/idempotency. Evidence: `messages/internal/types.go:88-154`, `messages/internal/service.go:18-54`, `delivery/internal/store.go:24-145` at observational `3094e0279a62739dd934411ba6dd010ded7561bb`. | Task/project/review vocabulary, Postgres roles, deployment/review ceremony. |
| ANP | Envelope layering, logical-versus-transport identity, and `operation_id`/`message_id`. | Treating a network protocol as local wake/queue/receipt solution; DID/TLS/federation/E2EE are future-gateway concerns. |
| dsh-awiki | Provider/service/consumer split, canonical sync, durable routes/watermarks, per-conversation serialization/idempotency. | AWiki identity/runtime and an AGPL core dependency. |

Den's extraction rule is directly applicable: replayed records must not create,
claim, wake, retry, complete, or cancel executable work
(`docs/messages-lifeboat-contract.md:27-44`).

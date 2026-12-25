package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"crew-services/internal/store"
)

func (s *Store) LookupDeliveryOperation(ctx context.Context, adapterID, operationID string) (store.DeliveryOperationLookup, error) {
	return lookupDeliveryReceipt(ctx, s.db, adapterID, operationID)
}

func lookupDeliveryReceipt(ctx context.Context, q queryer, adapterID, operationID string) (store.DeliveryOperationLookup, error) {
	var fingerprint, encoded string
	err := q.QueryRowContext(ctx, `SELECT fingerprint, result_json FROM adapter_operation_receipts WHERE adapter_id=? AND operation_id=?`, adapterID, operationID).Scan(&fingerprint, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return store.DeliveryOperationLookup{}, nil
	}
	if err != nil {
		return store.DeliveryOperationLookup{}, fmt.Errorf("read delivery operation receipt: %w", err)
	}
	var result store.DeliveryOperationResult
	if err := json.Unmarshal([]byte(encoded), &result); err != nil {
		return store.DeliveryOperationLookup{}, fmt.Errorf("decode delivery operation receipt: %w", err)
	}
	return store.DeliveryOperationLookup{Found: true, Fingerprint: fingerprint, Result: result}, nil
}

// DeliveryOperation owns every adapter-driven delivery transition. Receipt
// replay happens before lease/binding/state checks and is repeated inside the
// transaction to make concurrent first attempts deterministic.
func (s *Store) DeliveryOperation(ctx context.Context, now time.Time, r store.DeliveryOperationRequest) (store.DeliveryOperationResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return store.DeliveryOperationResult{}, fmt.Errorf("begin delivery operation: %w", err)
	}
	defer tx.Rollback()
	if old, err := lookupDeliveryReceipt(ctx, tx, r.AdapterID, r.OperationID); err != nil {
		return store.DeliveryOperationResult{}, err
	} else if old.Found {
		if old.Fingerprint != r.Fingerprint {
			return store.DeliveryOperationResult{}, store.ErrOperationConflict
		}
		old.Result.Replayed = true
		old.Result.Claim.Replayed = true
		return old.Result, nil
	}
	var result store.DeliveryOperationResult
	switch r.Kind {
	case "claim":
		result, err = s.claim(ctx, tx, now, r)
	case "renew", "release", "begin_dispatch", "fail_claimed":
		result, err = s.claimTransition(ctx, tx, now, r)
	case "acknowledge", "fail", "outcome_unknown":
		result, err = s.reconcile(ctx, tx, now, r)
	case "not_inserted":
		result, err = s.notInserted(ctx, tx, now, r)
	default:
		err = fmt.Errorf("unknown delivery operation %q", r.Kind)
	}
	if err != nil {
		return store.DeliveryOperationResult{}, err
	}
	// A claim that claimed nothing is an observation, not a transition, so it
	// leaves no receipt: retrying the operation simply observes again. Any
	// expired heads it terminalized on the way are still committed.
	if r.Kind == "claim" && !result.Claim.Claimed {
		if err := tx.Commit(); err != nil {
			return store.DeliveryOperationResult{}, fmt.Errorf("commit delivery operation: %w", err)
		}
		return result, nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return store.DeliveryOperationResult{}, fmt.Errorf("encode delivery operation receipt: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO adapter_operation_receipts (adapter_id,operation_id,kind,fingerprint,result_json,created_at) VALUES (?,?,?,?,?,?)`, r.AdapterID, r.OperationID, r.Kind, r.Fingerprint, string(encoded), timestamp(now)); err != nil {
		return store.DeliveryOperationResult{}, fmt.Errorf("record delivery operation receipt: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return store.DeliveryOperationResult{}, fmt.Errorf("commit delivery operation: %w", err)
	}
	return result, nil
}

// PruneDeliveryOperations deletes at most limit adapter operation receipts
// recorded before cutoff and reports how many it removed. Callers loop over
// small batches so the single connection is not held by one long delete.
func (s *Store) PruneDeliveryOperations(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM adapter_operation_receipts WHERE rowid IN (SELECT rowid FROM adapter_operation_receipts WHERE created_at < ? LIMIT ?)`, timestamp(cutoff), limit)
	if err != nil {
		return 0, fmt.Errorf("prune delivery operation receipts: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count pruned delivery operation receipts: %w", err)
	}
	return removed, nil
}

func (s *Store) claim(ctx context.Context, tx *sql.Tx, now time.Time, r store.DeliveryOperationRequest) (store.DeliveryOperationResult, error) {
	lease, err := currentLease(ctx, tx, now, r.AdapterID, r.LeaseToken)
	if err != nil {
		return store.DeliveryOperationResult{}, err
	}
	route, err := claimRoute(ctx, tx, r)
	if err != nil {
		return store.DeliveryOperationResult{}, err
	}
	if route.reason != "" {
		return noClaim(route.reason, nil), nil
	}
	binding := route.binding
	for {
		head, found, err := headForUpdate(ctx, tx, r.Address, r.Generation, r.Availability)
		if err != nil {
			return store.DeliveryOperationResult{}, err
		}
		if !found {
			return noClaim("no_work", nil), nil
		}
		if head.State != "queued" {
			head = publicDelivery(head)
			return noClaim("head_"+head.State, &head), nil
		}
		if terminal, reason, err := queuedInvalid(ctx, tx, now, head); err != nil {
			return store.DeliveryOperationResult{}, err
		} else if terminal {
			state := "failed"
			if reason == "ttl_expired" {
				state = "expired"
			}
			if err := terminalize(ctx, tx, now, head.DeliveryID, state, reason); err != nil {
				return store.DeliveryOperationResult{}, err
			}
			continue
		}
		message, found, err := readMessage(ctx, tx, head.MessageID)
		if err != nil {
			return store.DeliveryOperationResult{}, err
		}
		if !found {
			return store.DeliveryOperationResult{}, store.ErrNotFound
		}
		action, reason := claimAction(message.ActivationPolicy, binding.Capabilities, r.Availability)
		if action == "" {
			head = publicDelivery(head)
			return noClaim(reason, &head), nil
		}
		expires := now.UTC().Add(r.ClaimDuration)
		_, err = tx.ExecContext(ctx, `UPDATE deliveries SET state='claimed',attempt_count=attempt_count+1,claim_owner_adapter_id=?,claim_owner_instance_id=?,claim_token=?,claim_expires_at=?,claimed_at=?,dispatch_action=?,claim_holding_id=? WHERE delivery_id=? AND state='queued'`, r.AdapterID, lease.InstanceID, r.GeneratedClaimToken, timestamp(expires), timestamp(now), action, route.holdingID, head.DeliveryID)
		if err != nil {
			return store.DeliveryOperationResult{}, fmt.Errorf("claim delivery: %w", err)
		}
		updated, _, err := readDelivery(ctx, tx, head.DeliveryID)
		if err != nil {
			return store.DeliveryOperationResult{}, err
		}
		updated = publicDelivery(updated)
		return store.DeliveryOperationResult{Claim: store.ClaimResult{Claimed: true, Message: &message, Delivery: &updated, ClaimToken: r.GeneratedClaimToken, DispatchAction: action, HolderAddress: route.holder}}, nil
	}
}
func noClaim(reason string, head *store.Delivery) store.DeliveryOperationResult {
	return store.DeliveryOperationResult{Claim: store.ClaimResult{Claimed: false, Reason: reason, Head: head}}
}

// headForUpdate is the delivery an address hands out next. Whatever is already
// claimed or dispatching comes first, so an address never has two in flight.
// Then the oldest queued message, except that outside a turn a no_wake
// message, which can only join a turn, gives way to the oldest message that
// can start one: it used to hold that message back for hours (2026-12-15). It
// keeps its place among the rest and goes out once a turn is running.
func headForUpdate(ctx context.Context, q queryer, address string, generation int64, availability string) (store.Delivery, bool, error) {
	row := q.QueryRowContext(ctx, deliveryProjection+` FROM deliveries WHERE recipient_address=? AND recipient_generation=? AND state NOT IN ('delivered','failed','expired','cancelled','outcome_unknown')
		ORDER BY state='queued',
			?<>'busy' AND EXISTS (SELECT 1 FROM messages m WHERE m.message_id=deliveries.message_id AND m.activation_policy IN ('no_wake','never_wake')),
			accepted_sequence ASC LIMIT 1`, address, generation, availability)
	v, err := scanDelivery(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Delivery{}, false, nil
	}
	if err != nil {
		return store.Delivery{}, false, err
	}
	return v, true, nil
}
func queuedInvalid(ctx context.Context, q queryer, now time.Time, d store.Delivery) (bool, string, error) {
	if !d.ExpiresAt.After(now) {
		return true, "ttl_expired", nil
	}
	reason, err := undeliverableReason(ctx, q, d.RecipientAddress, d.RecipientGeneration)
	return reason != "", reason, err
}

// route is what a claim delivers through: the recipient's own binding, or for
// a seat, the current holder's session binding.
type route struct {
	binding   store.Binding
	holder    string
	holdingID int64
	reason    string // set when there is nothing to claim through
}

func claimRoute(ctx context.Context, q queryer, r store.DeliveryOperationRequest) (route, error) {
	if !store.IsSeatAddress(r.Address) {
		binding, err := ownedBinding(ctx, q, r.Address, r.AdapterID)
		if err != nil {
			return route{}, err
		}
		if binding.Generation != r.Generation {
			return route{}, store.ErrConflict
		}
		return route{binding: binding}, nil
	}
	// Seat mail queues on the seat and is resolved to its holder only now, so
	// a change of holder carries queued mail over to the next one.
	row, found, err := readSeatRow(ctx, q, r.Address)
	if err != nil {
		return route{}, err
	}
	if !found {
		return route{}, store.ErrSeatNotFound
	}
	if row.retired || row.generation != r.Generation {
		return route{}, store.ErrConflict
	}
	if !row.current.Valid {
		return route{reason: "seat_vacant"}, nil
	}
	holding, err := readHolding(ctx, q, row.address, row.current.Int64)
	if err != nil {
		return route{}, err
	}
	binding, err := ownedBinding(ctx, q, holding.HolderAddress, r.AdapterID)
	if err != nil {
		return route{}, err
	}
	if binding.Generation != holding.HolderGeneration {
		return route{reason: "holding_stale"}, nil
	}
	return route{binding: binding, holder: holding.HolderAddress, holdingID: holding.HoldingID}, nil
}

func ownedBinding(ctx context.Context, q queryer, address, adapterID string) (store.Binding, error) {
	binding, found, err := readBinding(ctx, q, address)
	if err != nil {
		return store.Binding{}, err
	}
	if !found {
		return store.Binding{}, store.ErrNotFound
	}
	if !binding.Bound {
		return store.Binding{}, store.ErrNotBound
	}
	if binding.AdapterID != adapterID {
		return store.Binding{}, store.ErrAdapterMismatch
	}
	return binding, nil
}

func claimAction(policy string, caps []string, availability string) (string, string) {
	has := func(want string) bool {
		for _, v := range caps {
			if v == want {
				return true
			}
		}
		return false
	}
	policy, _ = store.NormalizePolicy(policy)
	if policy == store.PolicyNoWake {
		// A no_wake message rides along with work the target is already doing;
		// it waits in the queue while the target is idle or not running.
		if availability == store.AvailabilityBusy && has(store.CapabilityDeliverNextStep) {
			return "deliver_next_step", ""
		}
		return "", "not_eligible"
	}
	switch availability {
	case store.AvailabilityBusy:
		if policy == store.PolicyNextStep && has(store.CapabilityDeliverNextStep) {
			return "deliver_next_step", ""
		}
		// A next_step message to an adapter that cannot reach the active turn
		// falls back to the next turn: later than asked, never earlier.
		if has(store.CapabilityDurableNextTurn) {
			return "register_next_turn", ""
		}
		if has(store.CapabilityPendingNotice) {
			// A notification is informational only: it leaves executable work
			// queued and never becomes a dispatch or delivery fact.
			return "", "pending_notification"
		}
	case store.AvailabilityIdle:
		if has(store.CapabilityDeliverWhenIdle) {
			return "deliver_at_idle", ""
		}
	case store.AvailabilityInactive:
		if has(store.CapabilityWakeInactive) {
			return "wake_then_deliver", ""
		}
	}
	return "", "not_eligible"
}

func (s *Store) claimTransition(ctx context.Context, tx *sql.Tx, now time.Time, r store.DeliveryOperationRequest) (store.DeliveryOperationResult, error) {
	d, found, err := readDelivery(ctx, tx, r.DeliveryID)
	if err != nil {
		return store.DeliveryOperationResult{}, err
	}
	if !found {
		return store.DeliveryOperationResult{}, store.ErrNotFound
	}
	lease, err := claimFence(ctx, tx, now, d, r)
	if err != nil {
		return store.DeliveryOperationResult{}, err
	}
	_ = lease
	switch r.Kind {
	case "renew":
		if d.State != "claimed" {
			return store.DeliveryOperationResult{}, store.ErrConflict
		}
		expires := now.Add(r.ClaimDuration)
		_, err = tx.ExecContext(ctx, `UPDATE deliveries SET claim_expires_at=? WHERE delivery_id=?`, timestamp(expires), d.DeliveryID)
	case "release":
		if d.State != "claimed" {
			return store.DeliveryOperationResult{}, store.ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE deliveries SET state='queued',claim_owner_adapter_id='',claim_owner_instance_id='',claim_token='',claim_expires_at=NULL,claimed_at=NULL,dispatch_action='' WHERE delivery_id=?`, d.DeliveryID)
	case "begin_dispatch":
		if d.State != "claimed" {
			return store.DeliveryOperationResult{}, store.ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE deliveries SET state='dispatching',native_attempt_ref=?,dispatching_at=? WHERE delivery_id=?`, r.NativeAttemptRef, timestamp(now), d.DeliveryID)
	case "fail_claimed":
		if d.State != "claimed" {
			return store.DeliveryOperationResult{}, store.ErrConflict
		}
		err = terminalize(ctx, tx, now, d.DeliveryID, "failed", "adapter_failed")
	}
	if err != nil {
		return store.DeliveryOperationResult{}, fmt.Errorf("transition %s: %w", r.Kind, err)
	}
	updated, _, err := readDelivery(ctx, tx, d.DeliveryID)
	return store.DeliveryOperationResult{Delivery: publicDelivery(updated)}, err
}
func claimFence(ctx context.Context, tx *sql.Tx, now time.Time, d store.Delivery, r store.DeliveryOperationRequest) (store.AdapterLease, error) {
	lease, err := currentLease(ctx, tx, now, r.AdapterID, r.LeaseToken)
	if err != nil {
		return store.AdapterLease{}, err
	}
	if d.ClaimOwnerAdapterID != r.AdapterID || d.ClaimOwnerInstanceID != lease.InstanceID || d.ClaimToken != r.ClaimToken {
		return store.AdapterLease{}, store.ErrClaimFenced
	}
	if d.ClaimExpiresAt == nil || !d.ClaimExpiresAt.After(now) {
		return store.AdapterLease{}, store.ErrLeaseExpired
	}
	return lease, nil
}
func (s *Store) reconcile(ctx context.Context, tx *sql.Tx, now time.Time, r store.DeliveryOperationRequest) (store.DeliveryOperationResult, error) {
	d, found, err := readDelivery(ctx, tx, r.DeliveryID)
	if err != nil {
		return store.DeliveryOperationResult{}, err
	}
	if !found {
		return store.DeliveryOperationResult{}, store.ErrNotFound
	}
	// An unknown outcome is the one settled state that later proof may correct:
	// the message was in the runtime after all. The checks below are the same.
	late := d.State == "outcome_unknown" && r.Kind == "acknowledge"
	if d.State != "dispatching" && !late {
		return store.DeliveryOperationResult{}, store.ErrConflict
	}
	if d.NativeAttemptRef != r.NativeAttemptRef {
		return store.DeliveryOperationResult{}, store.ErrClaimFenced
	}
	if _, err := currentLease(ctx, tx, now, r.AdapterID, r.LeaseToken); err != nil {
		return store.DeliveryOperationResult{}, err
	}
	// Dispatching is the native-side-effect boundary. Its durable claim owner,
	// rather than a later mutable address binding, authorizes reconciliation.
	if d.ClaimOwnerAdapterID != r.AdapterID {
		return store.DeliveryOperationResult{}, store.ErrAdapterMismatch
	}
	state, reason := "delivered", "native_accepted"
	if late {
		reason = "native_accepted_late"
	}
	if r.Kind == "fail" {
		state, reason = "failed", "native_failed"
	}
	if r.Kind == "outcome_unknown" {
		state, reason = "outcome_unknown", "native_outcome_unknown"
	}
	if err := terminalize(ctx, tx, now, d.DeliveryID, state, reason); err != nil {
		return store.DeliveryOperationResult{}, err
	}
	updated, _, err := readDelivery(ctx, tx, d.DeliveryID)
	return store.DeliveryOperationResult{Delivery: publicDelivery(updated)}, err
}

// notInserted returns a dispatching delivery to the queue when the
// claim-owning adapter instance knows its native attempt inserted nothing. It
// is the one way out of dispatching that is not terminal. The attempt stays
// counted, the rejected native_attempt_ref stays on the row until the next
// begin_dispatch replaces it, and accepted_sequence is untouched, so the
// delivery is still its address head and is claimed again before anything
// accepted after it.
func (s *Store) notInserted(ctx context.Context, tx *sql.Tx, now time.Time, r store.DeliveryOperationRequest) (store.DeliveryOperationResult, error) {
	d, found, err := readDelivery(ctx, tx, r.DeliveryID)
	if err != nil {
		return store.DeliveryOperationResult{}, err
	}
	if !found {
		return store.DeliveryOperationResult{}, store.ErrNotFound
	}
	lease, err := currentLease(ctx, tx, now, r.AdapterID, r.LeaseToken)
	if err != nil {
		return store.DeliveryOperationResult{}, err
	}
	if d.State != "dispatching" {
		return store.DeliveryOperationResult{}, store.ErrConflict
	}
	// Only the instance that made the attempt can know it inserted nothing.
	if d.ClaimOwnerAdapterID != r.AdapterID {
		return store.DeliveryOperationResult{}, store.ErrAdapterMismatch
	}
	if d.ClaimOwnerInstanceID != lease.InstanceID || d.ClaimToken != r.ClaimToken || d.NativeAttemptRef != r.NativeAttemptRef {
		return store.DeliveryOperationResult{}, store.ErrClaimFenced
	}
	if _, err := tx.ExecContext(ctx, `UPDATE deliveries SET state='queued',claim_owner_adapter_id='',claim_owner_instance_id='',claim_token='',claim_expires_at=NULL,claimed_at=NULL,dispatch_action='',dispatching_at=NULL WHERE delivery_id=? AND state='dispatching'`, d.DeliveryID); err != nil {
		return store.DeliveryOperationResult{}, fmt.Errorf("requeue not-inserted delivery: %w", err)
	}
	updated, _, err := readDelivery(ctx, tx, d.DeliveryID)
	return store.DeliveryOperationResult{Delivery: publicDelivery(updated), NotInsertedReason: r.FailureReason}, err
}
func terminalize(ctx context.Context, tx *sql.Tx, now time.Time, id, state, reason string) error {
	_, err := tx.ExecContext(ctx, `UPDATE deliveries SET state=?,terminal_reason=?,terminal_at=? WHERE delivery_id=?`, state, reason, timestamp(now), id)
	if err != nil {
		return err
	}
	return bridgeRoundDeliveryTerminal(ctx, tx, now, id, state, reason)
}

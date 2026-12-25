package sqlite_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"crew-services/internal/service"
	"crew-services/internal/sqlite"
)

func deliveryFixture(t *testing.T) (*mutableClock, *service.Service, func(), service.AdapterLease, service.AdapterLease, service.Binding) {
	t.Helper()
	clock := &mutableClock{now: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)}
	persistence, svc := newMessageService(t, filepath.Join(t.TempDir(), "delivery.db"), clock, idSequence("m1", "d1", "m2", "d2", "m3", "d3"))
	alpha := register(t, svc, "adapter.alpha", "sender-1")
	beta := register(t, svc, "adapter.beta", "recipient-1")
	if _, err := svc.PutBinding(context.Background(), service.PutBindingRequest{Address: "agent/alice", ActorAdapterID: alpha.AdapterID, LeaseToken: alpha.LeaseToken, AdapterID: alpha.AdapterID, TargetRef: "sender"}); err != nil {
		t.Fatal(err)
	}
	bob, err := svc.PutBinding(context.Background(), service.PutBindingRequest{Address: "agent/bob", ActorAdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, AdapterID: beta.AdapterID, TargetRef: "recipient", Capabilities: []string{"deliver_when_idle", "durable_next_turn", "wake_inactive", "pending_notification"}})
	if err != nil {
		t.Fatal(err)
	}
	return clock, svc, func() { _ = persistence.Close() }, alpha, beta, bob
}

func TestFencedDeliveryLifecycleReplayFIFOAndUnknownSettlement(t *testing.T) {
	ctx := context.Background()
	clock, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	first := submit(t, svc, alpha, "send-1", "first", time.Hour)
	claim, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-1", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "busy", ClaimDuration: time.Minute})
	if err != nil || !claim.Claimed || claim.DispatchAction != "register_next_turn" || claim.ClaimToken == "" {
		t.Fatalf("claim=%#v err=%v", claim, err)
	}
	if raw, _ := json.Marshal(claim.Delivery); string(raw) != "" && string(raw) != "null" && contains(string(raw), "claim_token") {
		t.Fatalf("observational delivery exposed claim token: %s", raw)
	}
	replay, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: "stale-token", OperationID: "claim-1", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "busy", ClaimDuration: time.Minute})
	if err != nil || !replay.Replayed || replay.ClaimToken != claim.ClaimToken {
		t.Fatalf("replay=%#v err=%v", replay, err)
	}
	if _, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-1", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute}); !hasCode(err, service.CodeOperationConflict) {
		t.Fatalf("changed claim reuse=%v", err)
	}
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-1", DeliveryID: first.Delivery.DeliveryID, ClaimToken: "wrong", NativeAttemptRef: "native-1"}); !hasCode(err, service.CodeClaimFenced) {
		t.Fatalf("wrong token=%v", err)
	}
	dispatching, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-1", DeliveryID: first.Delivery.DeliveryID, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-1"})
	if err != nil || dispatching.State != "dispatching" {
		t.Fatalf("begin=%#v %v", dispatching, err)
	}
	second := submit(t, svc, alpha, "send-2", "second", time.Hour)
	blocked, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-blocked", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute})
	if err != nil || blocked.Claimed || blocked.Reason != "head_dispatching" {
		t.Fatalf("fifo block=%#v %v", blocked, err)
	}
	delivered, err := svc.Acknowledge(ctx, service.ReconcileDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "ack-1", DeliveryID: first.Delivery.DeliveryID, NativeAttemptRef: "native-1"})
	if err != nil || delivered.State != "delivered" {
		t.Fatalf("ack=%#v %v", delivered, err)
	}
	secondClaim, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-2", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute})
	if err != nil || !secondClaim.Claimed || secondClaim.Delivery.DeliveryID != second.Delivery.DeliveryID {
		t.Fatalf("second=%#v %v", secondClaim, err)
	}
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-2", DeliveryID: second.Delivery.DeliveryID, ClaimToken: secondClaim.ClaimToken, NativeAttemptRef: "native-2"}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	settled, err := svc.SettlePending(ctx)
	if err != nil || len(settled) != 0 {
		t.Fatalf("live adapter dispatch settlement=%#v %v", settled, err)
	}
	clock.Advance(9 * time.Minute)
	settled, err = svc.SettlePending(ctx)
	if err != nil || len(settled) != 1 || settled[0].State != "outcome_unknown" {
		t.Fatalf("lost dispatch settlement=%#v %v", settled, err)
	}
	if persisted, err := svc.GetDelivery(ctx, second.Delivery.DeliveryID); err != nil || persisted.State != "outcome_unknown" {
		t.Fatalf("lost dispatch persisted=%#v %v", persisted, err)
	}
	// Late proof corrects an unknown outcome, under the same checks as any
	// acknowledgement, and nothing changes it after that.
	lease, err := svc.RegisterAdapter(ctx, service.RegisterAdapterRequest{AdapterID: beta.AdapterID, InstanceID: "beta-later", LeaseDuration: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	reconcile := func(op, ref string) service.ReconcileDeliveryRequest {
		return service.ReconcileDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: lease.LeaseToken, OperationID: op, DeliveryID: second.Delivery.DeliveryID, NativeAttemptRef: ref}
	}
	if _, err := svc.Acknowledge(ctx, reconcile("late-wrong", "native-other")); !hasCode(err, service.CodeClaimFenced) {
		t.Fatalf("late ack for another attempt=%v", err)
	}
	if _, err := svc.OutcomeUnknown(ctx, reconcile("late-unknown", "native-2")); err == nil {
		t.Fatal("an unknown outcome was settled twice")
	}
	corrected, err := svc.Acknowledge(ctx, reconcile("late", "native-2"))
	if err != nil || corrected.State != "delivered" || corrected.TerminalReason != "native_accepted_late" {
		t.Fatalf("late ack=%#v %v", corrected, err)
	}
	if _, err := svc.Acknowledge(ctx, reconcile("late-again", "native-2")); err == nil {
		t.Fatal("a delivered delivery was acknowledged again")
	}
}

func TestClaimEligibilityAndLeaseEquality(t *testing.T) {
	ctx := context.Background()
	clock, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	first, err := svc.SubmitMessage(ctx, service.SubmitMessageRequest{ProducerID: alpha.AdapterID, LeaseToken: alpha.LeaseToken, OperationID: "send-1", SenderAddress: "agent/alice", RecipientAddress: "agent/bob", Body: "first", ActivationPolicy: "never_wake", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	// The retired never_wake name is stored as no_wake. Bob's adapter cannot
	// reach an active turn, so the message waits whether bob is busy or idle.
	for _, availability := range []string{"busy", "idle"} {
		refused, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "no-wake-" + availability, RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: availability, ClaimDuration: time.Minute})
		if err != nil || refused.Claimed || refused.Reason != "not_eligible" {
			t.Fatalf("no_wake %s=%#v %v", availability, refused, err)
		}
	}
	if stored, err := svc.GetMessage(ctx, first.Message.MessageID); err != nil || stored.ActivationPolicy != "no_wake" {
		t.Fatalf("stored policy=%#v %v", stored, err)
	}
	if _, err := svc.CancelDelivery(ctx, first.Delivery.DeliveryID); err != nil {
		t.Fatal(err)
	}
	first, err = svc.SubmitMessage(ctx, service.SubmitMessageRequest{ProducerID: alpha.AdapterID, LeaseToken: alpha.LeaseToken, OperationID: "send-2", SenderAddress: "agent/alice", RecipientAddress: "agent/bob", Body: "second", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	if _, err := svc.ReleaseDelivery(ctx, service.ReleaseDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "release", DeliveryID: first.Delivery.DeliveryID, ClaimToken: claim.ClaimToken}); !hasCode(err, service.CodeLeaseExpired) {
		t.Fatalf("equality release=%v", err)
	}
	settled, err := svc.SettlePending(ctx)
	if err != nil || len(settled) != 1 || settled[0].State != "queued" {
		t.Fatalf("release stale claim=%#v %v", settled, err)
	}
}

func TestReplacementInstanceReconcilesDispatchButCannotUseOldClaim(t *testing.T) {
	ctx := context.Background()
	_, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	first := submit(t, svc, alpha, "send-1", "first", time.Hour)
	claim, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-1", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-1", DeliveryID: first.Delivery.DeliveryID, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-1"}); err != nil {
		t.Fatal(err)
	}
	replacement := registerWithPrevious(t, svc, beta.AdapterID, "recipient-2", beta.LeaseToken)
	if _, err := svc.ReleaseDelivery(ctx, service.ReleaseDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "old-release", DeliveryID: first.Delivery.DeliveryID, ClaimToken: claim.ClaimToken}); !hasCode(err, service.CodeLeaseFenced) {
		t.Fatalf("old instance=%v", err)
	}
	ack, err := svc.Acknowledge(ctx, service.ReconcileDeliveryRequest{AdapterID: replacement.AdapterID, LeaseToken: replacement.LeaseToken, OperationID: "replacement-ack", DeliveryID: first.Delivery.DeliveryID, NativeAttemptRef: "native-1"})
	if err != nil || ack.State != "delivered" {
		t.Fatalf("replacement reconciliation=%#v %v", ack, err)
	}
}

func TestClaimAtTTLExpiryTerminalizesExpired(t *testing.T) {
	ctx := context.Background()
	clock, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	first := submit(t, svc, alpha, "send-expiring", "first", time.Minute)
	clock.Advance(time.Minute)
	claim, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-expired", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute})
	if err != nil || claim.Claimed || claim.Reason != "no_work" {
		t.Fatalf("claim expired=%#v %v", claim, err)
	}
	delivery, err := svc.GetDelivery(ctx, first.Delivery.DeliveryID)
	if err != nil || delivery.State != "expired" || delivery.TerminalReason != "ttl_expired" {
		t.Fatalf("expired delivery=%#v %v", delivery, err)
	}
}

func TestCancelClaimedReturnsStoredTerminalRecord(t *testing.T) {
	ctx := context.Background()
	_, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	first := submit(t, svc, alpha, "send-cancel", "first", time.Hour)
	claim, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-cancel", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := svc.CancelDelivery(ctx, first.Delivery.DeliveryID)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.State != "cancelled" || cancelled.ClaimOwnerAdapterID != "" || cancelled.ClaimOwnerInstanceID != "" || cancelled.ClaimExpiresAt != nil || cancelled.ClaimedAt != nil || cancelled.DispatchAction != "" {
		t.Fatalf("cancel response retained claim metadata: %#v", cancelled)
	}
	persisted, err := svc.GetDelivery(ctx, first.Delivery.DeliveryID)
	if err != nil || !reflect.DeepEqual(persisted, cancelled) {
		t.Fatalf("cancel readback=%#v err=%v response=%#v", persisted, err, cancelled)
	}
	_ = claim
}

func TestDispatchReconcilesAfterRebindByDurableAttemptOwner(t *testing.T) {
	ctx := context.Background()
	_, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	first := submit(t, svc, alpha, "send-rebind", "first", time.Hour)
	claim, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-rebind", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-rebind", DeliveryID: first.Delivery.DeliveryID, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-rebind"}); err != nil {
		t.Fatal(err)
	}
	gamma := register(t, svc, "adapter.gamma", "gamma-1")
	if _, err := svc.PutBinding(ctx, service.PutBindingRequest{Address: "agent/bob", ActorAdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, AdapterID: gamma.AdapterID, TargetRef: "recipient-next", ExpectedRevision: pointer(bob.Revision)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Acknowledge(ctx, service.ReconcileDeliveryRequest{AdapterID: gamma.AdapterID, LeaseToken: gamma.LeaseToken, OperationID: "gamma-ack", DeliveryID: first.Delivery.DeliveryID, NativeAttemptRef: "native-rebind"}); !hasCode(err, service.CodeAdapterMismatch) {
		t.Fatalf("different adapter reconcile=%v", err)
	}
	replacement := registerWithPrevious(t, svc, beta.AdapterID, "recipient-2", beta.LeaseToken)
	ack, err := svc.Acknowledge(ctx, service.ReconcileDeliveryRequest{AdapterID: replacement.AdapterID, LeaseToken: replacement.LeaseToken, OperationID: "beta-ack", DeliveryID: first.Delivery.DeliveryID, NativeAttemptRef: "native-rebind"})
	if err != nil || ack.State != "delivered" {
		t.Fatalf("owner reconcile=%#v %v", ack, err)
	}
}

func TestPendingNotificationIsDurableNoClaim(t *testing.T) {
	ctx := context.Background()
	_, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	if _, err := svc.PutBinding(ctx, service.PutBindingRequest{Address: "agent/bob", ActorAdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, AdapterID: beta.AdapterID, TargetRef: bob.TargetRef, Capabilities: []string{"pending_notification"}, ExpectedRevision: pointer(bob.Revision)}); err != nil {
		t.Fatal(err)
	}
	first := submit(t, svc, alpha, "send-notice", "first", time.Hour)
	result, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-notice", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "busy", ClaimDuration: time.Minute})
	if err != nil || result.Claimed || result.Reason != "pending_notification" || result.DispatchAction != "" {
		t.Fatalf("notification claim=%#v %v", result, err)
	}
	delivery, err := svc.GetDelivery(ctx, first.Delivery.DeliveryID)
	if err != nil || delivery.State != "queued" {
		t.Fatalf("notification state=%#v %v", delivery, err)
	}
	if _, err := svc.Acknowledge(ctx, service.ReconcileDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "notice-ack", DeliveryID: first.Delivery.DeliveryID, NativeAttemptRef: "none"}); !hasCode(err, service.CodeConflict) {
		t.Fatalf("notification acknowledge=%v", err)
	}
}

func TestDispatchReaperUsesOwnerLeaseNotOldClaimTTL(t *testing.T) {
	ctx := context.Background()
	clock := &mutableClock{now: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)}
	persistence, svc := newService(t, filepath.Join(t.TempDir(), "owner-lease.db"), clock, tokenSequence("alpha", "beta", "claim"))
	defer persistence.Close()
	alpha, err := svc.RegisterAdapter(ctx, service.RegisterAdapterRequest{AdapterID: "adapter.alpha", InstanceID: "alpha", LeaseDuration: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := svc.RegisterAdapter(ctx, service.RegisterAdapterRequest{AdapterID: "adapter.beta", InstanceID: "beta", LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutBinding(ctx, service.PutBindingRequest{Address: "agent/alice", ActorAdapterID: alpha.AdapterID, LeaseToken: alpha.LeaseToken, AdapterID: alpha.AdapterID, TargetRef: "alice"}); err != nil {
		t.Fatal(err)
	}
	bob, err := svc.PutBinding(ctx, service.PutBindingRequest{Address: "agent/bob", ActorAdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, AdapterID: beta.AdapterID, TargetRef: "bob", Capabilities: []string{"deliver_when_idle"}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := svc.SubmitMessage(ctx, service.SubmitMessageRequest{ProducerID: alpha.AdapterID, LeaseToken: alpha.LeaseToken, OperationID: "send", SenderAddress: "agent/alice", RecipientAddress: "agent/bob", Body: "first", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin", DeliveryID: first.Delivery.DeliveryID, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native"}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	settled, err := svc.SettlePending(ctx)
	if err != nil || len(settled) != 1 || settled[0].State != "outcome_unknown" {
		t.Fatalf("owner lease reaper=%#v %v", settled, err)
	}
}

func contains(value, part string) bool {
	return len(value) >= len(part) && (func() bool {
		for i := 0; i+len(part) <= len(value); i++ {
			if value[i:i+len(part)] == part {
				return true
			}
		}
		return false
	})()
}

func TestNoWorkClaimLeavesNoReceiptSoItsRetryObservesNewWork(t *testing.T) {
	ctx := context.Background()
	_, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	request := service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "poll-claim", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute}
	empty, err := svc.ClaimDelivery(ctx, request)
	if err != nil || empty.Claimed || empty.Reason != "no_work" {
		t.Fatalf("empty claim=%#v %v", empty, err)
	}
	first := submit(t, svc, alpha, "send-after-poll", "first", time.Hour)
	// A different availability would conflict with a stored receipt's fingerprint.
	request.Availability = "busy"
	claim, err := svc.ClaimDelivery(ctx, request)
	if err != nil || !claim.Claimed || claim.Replayed || claim.Delivery.DeliveryID != first.Delivery.DeliveryID {
		t.Fatalf("retried claim=%#v %v", claim, err)
	}
	replay, err := svc.ClaimDelivery(ctx, request)
	if err != nil || !replay.Replayed || replay.ClaimToken != claim.ClaimToken {
		t.Fatalf("successful claim was not replayable: %#v %v", replay, err)
	}
}

func TestPruneDeliveryOperationsRemovesOnlyReceiptsPastRetention(t *testing.T) {
	ctx := context.Background()
	clock := &mutableClock{now: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)}
	persistence, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "retention.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer persistence.Close()
	svc, err := service.New(persistence, clock, service.WithMaxLeaseDuration(time.Hour), service.WithMaxTTLDuration(time.Hour), service.WithRetention(7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	alpha := register(t, svc, "adapter.alpha", "sender-1")
	beta := register(t, svc, "adapter.beta", "recipient-1")
	if _, err := svc.PutBinding(ctx, service.PutBindingRequest{Address: "agent/alice", ActorAdapterID: alpha.AdapterID, LeaseToken: alpha.LeaseToken, AdapterID: alpha.AdapterID, TargetRef: "sender"}); err != nil {
		t.Fatal(err)
	}
	bob, err := svc.PutBinding(ctx, service.PutBindingRequest{Address: "agent/bob", ActorAdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, AdapterID: beta.AdapterID, TargetRef: "recipient", Capabilities: []string{"deliver_when_idle"}})
	if err != nil {
		t.Fatal(err)
	}
	submit(t, svc, alpha, "send-old", "old", time.Hour)
	old := service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-old", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute}
	claim, err := svc.ClaimDelivery(ctx, old)
	if err != nil || !claim.Claimed {
		t.Fatalf("old claim=%#v %v", claim, err)
	}
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-old", DeliveryID: claim.Delivery.DeliveryID, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Acknowledge(ctx, service.ReconcileDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "ack-old", DeliveryID: claim.Delivery.DeliveryID, NativeAttemptRef: "native-old"}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(7*24*time.Hour + time.Minute)
	alpha = registerWithPrevious(t, svc, alpha.AdapterID, "sender-1", alpha.LeaseToken)
	beta = registerWithPrevious(t, svc, beta.AdapterID, "recipient-1", beta.LeaseToken)
	fresh := service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-fresh", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute}
	submit(t, svc, alpha, "send-fresh", "fresh", time.Hour)
	if claim, err := svc.ClaimDelivery(ctx, fresh); err != nil || !claim.Claimed {
		t.Fatalf("fresh claim=%#v %v", claim, err)
	}
	removed, err := svc.PruneDeliveryOperations(ctx)
	if err != nil || removed != 3 {
		t.Fatalf("pruned=%d err=%v", removed, err)
	}
	if replay, err := svc.ClaimDelivery(ctx, fresh); err != nil || !replay.Replayed {
		t.Fatalf("fresh receipt was pruned: %#v %v", replay, err)
	}
	// The pruned operation runs again under current state instead of replaying.
	if again, err := svc.ClaimDelivery(ctx, old); err == nil && again.Replayed {
		t.Fatalf("old receipt survived retention: %#v", again)
	}
}

func TestNotInsertedRequeuesDispatchingHeadForTheClaimOwnerOnly(t *testing.T) {
	ctx := context.Background()
	_, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	first := submit(t, svc, alpha, "send-1", "first", time.Hour)
	id := first.Delivery.DeliveryID
	claimReq := func(op string) service.ClaimDeliveryRequest {
		return service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: op, RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute}
	}
	claim, err := svc.ClaimDelivery(ctx, claimReq("claim-1"))
	if err != nil || !claim.Claimed {
		t.Fatalf("claim=%#v %v", claim, err)
	}
	req := service.NotInsertedRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "requeue-1", DeliveryID: id, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-1", Reason: "steer_rejected"}
	// Only a dispatching delivery can be reported not inserted.
	if _, err := svc.NotInserted(ctx, req); !hasCode(err, service.CodeConflict) {
		t.Fatalf("claimed not-inserted=%v", err)
	}
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-1", DeliveryID: id, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-1"}); err != nil {
		t.Fatal(err)
	}
	second := submit(t, svc, alpha, "send-2", "second", time.Hour)
	for name, bad := range map[string]struct {
		mutate func(*service.NotInsertedRequest)
		code   service.ErrorCode
	}{
		"other adapter": {func(r *service.NotInsertedRequest) { r.AdapterID, r.LeaseToken = alpha.AdapterID, alpha.LeaseToken }, service.CodeAdapterMismatch},
		"stale lease":   {func(r *service.NotInsertedRequest) { r.LeaseToken = "stale" }, service.CodeLeaseFenced},
		"wrong token":   {func(r *service.NotInsertedRequest) { r.ClaimToken = "wrong" }, service.CodeClaimFenced},
		"wrong attempt": {func(r *service.NotInsertedRequest) { r.NativeAttemptRef = "native-0" }, service.CodeClaimFenced},
		"bad reason":    {func(r *service.NotInsertedRequest) { r.Reason = "Steer rejected!" }, service.CodeInvalid},
	} {
		r := req
		r.OperationID = "bad-" + name
		bad.mutate(&r)
		if _, err := svc.NotInserted(ctx, r); !hasCode(err, bad.code) {
			t.Fatalf("%s: err=%v want %s", name, err, bad.code)
		}
	}
	requeued, err := svc.NotInserted(ctx, req)
	if err != nil || requeued.State != "queued" || requeued.AttemptCount != 1 || requeued.NativeAttemptRef != "native-1" || requeued.ClaimOwnerAdapterID != "" || requeued.DispatchingAt != nil || requeued.TerminalAt != nil {
		t.Fatalf("requeued=%#v %v", requeued, err)
	}
	replay, err := svc.NotInserted(ctx, req)
	if err != nil || !reflect.DeepEqual(replay, requeued) {
		t.Fatalf("replay=%#v %v", replay, err)
	}
	changed := req
	changed.Reason = "other_reason"
	if _, err := svc.NotInserted(ctx, changed); !hasCode(err, service.CodeOperationConflict) {
		t.Fatalf("changed replay=%v", err)
	}
	// The requeued delivery is still the address head and is claimed again
	// before the message accepted after it.
	again, err := svc.ClaimDelivery(ctx, claimReq("claim-2"))
	if err != nil || !again.Claimed || again.Delivery.DeliveryID != id || again.Delivery.AttemptCount != 2 || again.ClaimToken == claim.ClaimToken {
		t.Fatalf("reclaim=%#v %v", again, err)
	}
	// The old claim token no longer fences anything.
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-stale", DeliveryID: id, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-2"}); !hasCode(err, service.CodeClaimFenced) {
		t.Fatalf("stale claim begin=%v", err)
	}
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-2", DeliveryID: id, ClaimToken: again.ClaimToken, NativeAttemptRef: "native-2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Acknowledge(ctx, service.ReconcileDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "ack-2", DeliveryID: id, NativeAttemptRef: "native-2"}); err != nil {
		t.Fatal(err)
	}
	next, err := svc.ClaimDelivery(ctx, claimReq("claim-3"))
	if err != nil || !next.Claimed || next.Delivery.DeliveryID != second.Delivery.DeliveryID {
		t.Fatalf("next=%#v %v", next, err)
	}
}

func TestNotInsertedIsFencedToTheInstanceThatDispatched(t *testing.T) {
	ctx := context.Background()
	_, svc, closeDB, alpha, beta, bob := deliveryFixture(t)
	defer closeDB()
	first := submit(t, svc, alpha, "send-1", "first", time.Hour)
	claim, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "claim-1", RecipientAddress: "agent/bob", RecipientGeneration: bob.Generation, Availability: "idle", ClaimDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin-1", DeliveryID: first.Delivery.DeliveryID, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-1"}); err != nil {
		t.Fatal(err)
	}
	replacement := registerWithPrevious(t, svc, beta.AdapterID, "recipient-2", beta.LeaseToken)
	// A replacement instance can reconcile the dispatch but cannot claim to
	// know the old instance's attempt inserted nothing.
	if _, err := svc.NotInserted(ctx, service.NotInsertedRequest{AdapterID: replacement.AdapterID, LeaseToken: replacement.LeaseToken, OperationID: "requeue", DeliveryID: first.Delivery.DeliveryID, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-1", Reason: "steer_rejected"}); !hasCode(err, service.CodeClaimFenced) {
		t.Fatalf("replacement not-inserted=%v", err)
	}
	if _, err := svc.NotInserted(ctx, service.NotInsertedRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "requeue-old", DeliveryID: first.Delivery.DeliveryID, ClaimToken: claim.ClaimToken, NativeAttemptRef: "native-1", Reason: "steer_rejected"}); !hasCode(err, service.CodeLeaseFenced) {
		t.Fatalf("old instance not-inserted=%v", err)
	}
}

// Outside a turn a no_wake message gives way to the first message that can
// start one. That message then blocks the address while it is in flight, even
// though the no_wake is older, and inside the turn the no_wake goes first.
func TestNoWakeGivesWayToAWakeOutsideATurn(t *testing.T) {
	ctx := context.Background()
	for _, availability := range []string{"idle", "inactive"} {
		t.Run(availability, func(t *testing.T) {
			_, svc, closeDB, alpha, beta, _ := deliveryFixture(t)
			defer closeDB()
			bob, err := svc.PutBinding(ctx, service.PutBindingRequest{Address: "agent/carol", ActorAdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, AdapterID: beta.AdapterID, TargetRef: "carol", Capabilities: []string{"deliver_next_step", "deliver_when_idle", "wake_inactive"}})
			if err != nil {
				t.Fatal(err)
			}
			send := func(op, policy string) string {
				t.Helper()
				sent, err := svc.SubmitMessage(ctx, service.SubmitMessageRequest{ProducerID: alpha.AdapterID, LeaseToken: alpha.LeaseToken, OperationID: op, SenderAddress: "agent/alice", RecipientAddress: "agent/carol", Body: op, ActivationPolicy: policy, TTL: time.Hour})
				if err != nil {
					t.Fatal(err)
				}
				return sent.Delivery.DeliveryID
			}
			claim := func(op, state string) service.ClaimDeliveryResult {
				t.Helper()
				got, err := svc.ClaimDelivery(ctx, service.ClaimDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: op, RecipientAddress: "agent/carol", RecipientGeneration: bob.Generation, Availability: state, ClaimDuration: time.Minute})
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			quiet := send("quiet", "no_wake")
			if got := claim("alone", availability); got.Claimed || got.Reason != "not_eligible" {
				t.Fatalf("a lone no_wake=%#v", got)
			}
			wake := send("wake", "next_step")
			send("later", "next_turn")
			got := claim("wake", availability)
			if !got.Claimed || got.Delivery.DeliveryID != wake {
				t.Fatalf("claim behind a no_wake=%#v", got)
			}
			if blocked := claim("while-claimed", "busy"); blocked.Claimed || blocked.Reason != "head_claimed" {
				t.Fatalf("second claim=%#v", blocked)
			}
			if _, err := svc.BeginDispatch(ctx, service.BeginDispatchRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "begin", DeliveryID: wake, ClaimToken: got.ClaimToken, NativeAttemptRef: "n-1"}); err != nil {
				t.Fatal(err)
			}
			if blocked := claim("while-dispatching", "busy"); blocked.Claimed || blocked.Reason != "head_dispatching" || blocked.Head.DeliveryID != wake {
				t.Fatalf("claim during a dispatch=%#v", blocked)
			}
			if _, err := svc.Acknowledge(ctx, service.ReconcileDeliveryRequest{AdapterID: beta.AdapterID, LeaseToken: beta.LeaseToken, OperationID: "ack", DeliveryID: wake, NativeAttemptRef: "n-1"}); err != nil {
				t.Fatal(err)
			}
			if inTurn := claim("in-turn", "busy"); !inTurn.Claimed || inTurn.Delivery.DeliveryID != quiet {
				t.Fatalf("in the turn=%#v", inTurn)
			}
		})
	}
}

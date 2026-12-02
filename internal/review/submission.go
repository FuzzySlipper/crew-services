package review

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	submissionSchema        = "crew_review.submission.v1"
	maxReviewSummaryBytes   = 64 * 1024
	defaultSubmissionAuthor = "@reviewer"
)

var githubCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// SubmitTaskForReview is the managed, runtime-neutral entry point. It owns
// the durable submission handoff and local job admission, while every review
// fact and gate state is read from Den through the narrow adapter interface.
func (s *Service) SubmitTaskForReview(ctx context.Context, request SubmissionRequest) (SubmissionReceipt, bool, error) {
	normalized, err := normalizeSubmissionRequest(request)
	if err != nil {
		return SubmissionReceipt{}, false, err
	}
	if normalized.CommitSHA == "" || normalized.BaseCommit == "" {
		resolver, ok := s.den.(SubmissionSourceResolver)
		if !ok {
			return SubmissionReceipt{}, false, &SubmissionError{Code: "source_resolution_unavailable", Message: "the configured Den adapter cannot resolve review SHAs", Retryable: true}
		}
		source, err := resolver.ResolveSubmissionSource(ctx, normalized)
		if err != nil {
			var refusal *SubmissionError
			if errors.As(err, &refusal) || errors.Is(err, ErrWorkspaceRequired) || errors.Is(err, ErrWorkspaceAmbiguous) {
				return SubmissionReceipt{}, false, err
			}
			return SubmissionReceipt{}, false, &SubmissionError{Code: "source_resolution_unavailable", Message: err.Error(), Retryable: true}
		}
		if normalized.CommitSHA == "" {
			normalized.CommitSHA = source.CommitSHA
		}
		if normalized.BaseCommit == "" {
			normalized.BaseCommit = source.BaseCommit
		}
		if !githubCommitPattern.MatchString(normalized.CommitSHA) || !githubCommitPattern.MatchString(normalized.BaseCommit) {
			return SubmissionReceipt{}, false, &SubmissionError{Code: "source_resolution_unavailable", Message: "source resolver did not return full commit and base SHAs", Retryable: true}
		}
	}
	store, ok := s.store.(SubmissionStore)
	if !ok {
		return SubmissionReceipt{}, false, ErrSubmissionStore
	}
	idempotencyKey := strings.TrimSpace(normalized.IdempotencyKey)
	if idempotencyKey == "" {
		idempotencyKey = submissionTargetKey(normalized)
	}
	materialHash, err := submissionMaterialHash(normalized)
	if err != nil {
		return SubmissionReceipt{}, false, err
	}
	record, replayed, err := store.AdmitSubmission(ctx, normalized, idempotencyKey, materialHash)
	if replayed || errors.Is(err, ErrConflict) {
		retired, retireErr := s.retireAfterChangesRequested(ctx, store, idempotencyKey)
		if retireErr != nil {
			return SubmissionReceipt{}, false, retireErr
		}
		if retired {
			record, replayed, err = store.AdmitSubmission(ctx, normalized, idempotencyKey, materialHash)
		}
	}
	if errors.Is(err, ErrConflict) {
		record, err = s.reviseSubmission(ctx, store, normalized, idempotencyKey, materialHash)
		replayed = err == nil
	}
	if err == nil && replayed {
		err = s.rerunInfrastructureFailure(ctx, record)
	}
	if err == nil && normalized.NotifyAddress != "" && normalized.NotifyAddress != record.Request.NotifyAddress {
		record, err = s.updateNotifyAddress(ctx, store, record, normalized.NotifyAddress)
	}
	if err != nil {
		return SubmissionReceipt{}, replayed, err
	}
	receipt, err := s.advanceSubmission(ctx, store, record, true)
	receipt.Replayed = replayed
	return receipt, replayed, err
}

// updateNotifyAddress records a notify address added or changed by a resend.
// The address is delivery metadata, so it never forks the submission.
func (s *Service) updateNotifyAddress(ctx context.Context, store SubmissionStore, record SubmissionRecord, address string) (SubmissionRecord, error) {
	addresses, ok := store.(NotifyAddressStore)
	if !ok {
		return record, nil
	}
	return addresses.SetSubmissionNotifyAddress(ctx, record.ID, address)
}

// reviseSubmission accepts a corrected summary or reviewer for the same
// review target while no reviewer job exists yet. Any other difference, or a
// submission that already admitted a job, stays an idempotency conflict.
func (s *Service) reviseSubmission(ctx context.Context, store SubmissionStore, request SubmissionRequest, idempotencyKey, materialHash string) (SubmissionRecord, error) {
	revisions, ok := store.(SubmissionRevisionStore)
	if !ok {
		return SubmissionRecord{}, ErrConflict
	}
	existing, err := revisions.SubmissionByKey(ctx, idempotencyKey)
	if err != nil {
		return SubmissionRecord{}, err
	}
	if existing.Phase == SubmissionJobAdmitted || submissionTargetKey(existing.Request) != submissionTargetKey(request) {
		return SubmissionRecord{}, ErrConflict
	}
	resetRound := existing.Request.ReviewSummary != request.ReviewSummary || existing.Request.Reviewer != request.Reviewer
	return revisions.ReviseSubmission(ctx, SubmissionRevision{
		ID: existing.ID, ExpectedHash: existing.MaterialHash, Request: request, MaterialHash: materialHash, ResetRound: resetRound,
	})
}

// retireAfterChangesRequested lets the same review target be submitted again
// after its reviewer returned changes_requested, for example when a finding
// was answered without a new commit. The finished submission keeps its record
// under a retired key, and the caller admits a fresh submission, which records
// a new Den round. A looks_good result, or a job still in flight, keeps the
// ordinary replay.
func (s *Service) retireAfterChangesRequested(ctx context.Context, store SubmissionStore, idempotencyKey string) (bool, error) {
	revisions, ok := store.(SubmissionRevisionStore)
	if !ok {
		return false, nil
	}
	existing, err := revisions.SubmissionByKey(ctx, idempotencyKey)
	if errors.Is(err, ErrNotFound) {
		// A concurrent resubmission already retired it.
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if existing.Phase != SubmissionJobAdmitted || existing.JobID == "" {
		return false, nil
	}
	job, err := s.store.Get(ctx, existing.JobID)
	if err != nil {
		return false, err
	}
	if job.State != Succeeded || job.Receipt == nil || job.Receipt.Verdict != "changes_requested" {
		return false, nil
	}
	if err := revisions.RetireSubmission(ctx, existing.ID, idempotencyKey); err != nil {
		return false, err
	}
	return true, nil
}

// rerunInfrastructureFailure lets a plain resubmit re-run a job that failed
// only because the reviewer runtime broke. Its Den round is still open, so
// the same job takes another attempt; any other failure keeps the replay.
func (s *Service) rerunInfrastructureFailure(ctx context.Context, record SubmissionRecord) error {
	if record.Phase != SubmissionJobAdmitted || record.JobID == "" {
		return nil
	}
	job, err := s.store.Get(ctx, record.JobID)
	if err != nil {
		return err
	}
	if !job.InfrastructureFailure() {
		return nil
	}
	if _, err := s.RetryFailed(ctx, job.ID); err != nil && !errors.Is(err, ErrTooLate) {
		return err
	}
	return nil
}

// AdvanceSubmissions moves unfinished submissions forward so a caller's single
// submit is enough: gate waits, Den unavailability, and checkout waits resolve
// here instead of through caller retries. It reports whether any submission
// was examined.
//
// Each submission's advance has its own timeout, so one stuck Den call or git
// command delays the pass by at most that long and the remaining submissions
// still advance. Every pass updates the heartbeat.
func (s *Service) AdvanceSubmissions(ctx context.Context) (examined bool, err error) {
	store, ok := s.store.(SubmissionAdvanceStore)
	if !ok {
		return false, nil
	}
	s.startSubmissionPass()
	var records []SubmissionRecord
	defer func() { s.finishSubmissionPass(len(records), err) }()
	records, err = store.ListUnfinishedSubmissions(ctx)
	if err != nil {
		return false, err
	}
	timeout := s.advanceTimeout
	if timeout <= 0 {
		timeout = DefaultSubmissionAdvanceTimeout
	}
	var advanceErrors []error
	for _, record := range records {
		if ctx.Err() != nil {
			advanceErrors = append(advanceErrors, ctx.Err())
			break
		}
		advanceCtx, cancel := context.WithTimeout(ctx, timeout)
		_, advanceErr := s.advanceSubmission(advanceCtx, store, record, false)
		if advanceErr == nil && advanceCtx.Err() != nil && ctx.Err() == nil {
			advanceErr = fmt.Errorf("advance exceeded %s", timeout)
		}
		cancel()
		if advanceErr != nil {
			advanceErrors = append(advanceErrors, fmt.Errorf("advance review submission %s: %w", record.ID, advanceErr))
		}
	}
	return len(records) > 0, errors.Join(advanceErrors...)
}

// DefaultSubmissionAdvanceTimeout bounds one submission's advance in a
// background pass: well above a healthy sequence of Den calls and a local
// git check, so only a stuck call reaches it.
const DefaultSubmissionAdvanceTimeout = 2 * time.Minute

// WithSubmissionAdvanceTimeout overrides DefaultSubmissionAdvanceTimeout.
func WithSubmissionAdvanceTimeout(timeout time.Duration) Option {
	return func(s *Service) { s.advanceTimeout = timeout }
}

// SubmissionLoopHeartbeat shows that the background submission pass is alive:
// when the last pass started and finished, how many submissions it examined,
// and its error. Running with an old LastPassStartedAt means a pass is stuck.
type SubmissionLoopHeartbeat struct {
	Running            bool      `json:"running"`
	LastPassStartedAt  time.Time `json:"last_pass_started_at,omitzero"`
	LastPassFinishedAt time.Time `json:"last_pass_finished_at,omitzero"`
	LastPassExamined   int       `json:"last_pass_examined"`
	LastPassError      string    `json:"last_pass_error,omitempty"`
	Passes             int64     `json:"passes"`
}

// SubmissionLoop returns the background submission pass heartbeat. It is
// zero until the first pass starts.
func (s *Service) SubmissionLoop() SubmissionLoopHeartbeat {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.submissionLoop
}

func (s *Service) startSubmissionPass() {
	now := s.clock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.submissionLoop.Running = true
	s.submissionLoop.LastPassStartedAt = now
}

func (s *Service) finishSubmissionPass(examined int, err error) {
	now := s.clock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.submissionLoop.Running = false
	s.submissionLoop.LastPassFinishedAt = now
	s.submissionLoop.LastPassExamined = examined
	s.submissionLoop.LastPassError = ""
	if err != nil {
		message := err.Error()
		if len(message) > 2048 {
			message = message[:2048]
		}
		s.submissionLoop.LastPassError = message
	}
	s.submissionLoop.Passes++
}

func normalizeSubmissionRequest(request SubmissionRequest) (SubmissionRequest, error) {
	request.ProjectID = strings.TrimSpace(request.ProjectID)
	request.Repository = strings.TrimSpace(request.Repository)
	request.CommitSHA = strings.ToLower(strings.TrimSpace(request.CommitSHA))
	request.Ref = strings.TrimSpace(request.Ref)
	request.BaseCommit = strings.ToLower(strings.TrimSpace(request.BaseCommit))
	request.ReviewSummary = strings.TrimSpace(request.ReviewSummary)
	request.Reviewer = strings.TrimSpace(request.Reviewer)
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	notifyAddress, err := normalizeNotifyAddress(request.NotifyAddress)
	if err != nil {
		return SubmissionRequest{}, err
	}
	request.NotifyAddress = notifyAddress
	if request.Reviewer == "" {
		request.Reviewer = defaultSubmissionAuthor
	}
	if request.ProjectID == "" {
		return SubmissionRequest{}, errors.New("project_id is required")
	}
	if request.TaskID <= 0 {
		return SubmissionRequest{}, errors.New("task_id must be positive")
	}
	if !validRepository(request.Repository) {
		return SubmissionRequest{}, errors.New("repository must be owner/name")
	}
	if request.CommitSHA != "" && !githubCommitPattern.MatchString(request.CommitSHA) {
		return SubmissionRequest{}, errors.New("commit_sha must be a full 40-character SHA")
	}
	if request.BaseCommit != "" && !githubCommitPattern.MatchString(request.BaseCommit) {
		return SubmissionRequest{}, errors.New("base_commit must be a full 40-character SHA when supplied")
	}
	if request.Ref == "" {
		return SubmissionRequest{}, errors.New("ref is required")
	}
	if request.SupersedesRound != nil && *request.SupersedesRound <= 0 {
		return SubmissionRequest{}, &SubmissionError{Code: "invalid_supersedes_round", Message: "supersedes_round must be positive"}
	}
	request.SupersedeReason = strings.TrimSpace(request.SupersedeReason)
	checks := make([]string, 0, len(request.RequiredChecks))
	seen := make(map[string]struct{}, len(request.RequiredChecks))
	for _, raw := range request.RequiredChecks {
		check := strings.TrimSpace(raw)
		if check == "" {
			return SubmissionRequest{}, errors.New("required_checks cannot contain empty checks")
		}
		if _, exists := seen[check]; exists {
			continue
		}
		seen[check] = struct{}{}
		checks = append(checks, check)
	}
	sort.Strings(checks)
	request.RequiredChecks = checks
	if request.ReviewSummary == "" {
		return SubmissionRequest{}, errors.New("review_summary_md is required")
	}
	if len([]byte(request.ReviewSummary)) > maxReviewSummaryBytes {
		return SubmissionRequest{}, fmt.Errorf("review_summary_md exceeds %d bytes", maxReviewSummaryBytes)
	}
	return request, nil
}

func validRepository(repository string) bool {
	parts := strings.Split(repository, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] != "" && !strings.ContainsAny(parts[0], " \t\r\n") && !strings.ContainsAny(parts[1], " \t\r\n")
}

func submissionTargetKey(request SubmissionRequest) string {
	identity, _ := json.Marshal(struct {
		ProjectID       string   `json:"project_id"`
		TaskID          int64    `json:"task_id"`
		Repository      string   `json:"repository"`
		CommitSHA       string   `json:"commit_sha"`
		Ref             string   `json:"ref"`
		RequiredChecks  []string `json:"required_checks"`
		BaseCommit      string   `json:"base_commit,omitempty"`
		SupersedesRound *int64   `json:"supersedes_round,omitempty"`
	}{request.ProjectID, request.TaskID, request.Repository, request.CommitSHA, request.Ref, request.RequiredChecks, request.BaseCommit, request.SupersedesRound})
	digest := sha256.Sum256(identity)
	return "crew-review-target:" + hex.EncodeToString(digest[:])
}

func submissionMaterialHash(request SubmissionRequest) (string, error) {
	request.NotifyAddress = ""
	material, err := json.Marshal(request)
	if err != nil {
		return "", fmt.Errorf("encode review submission material: %w", err)
	}
	digest := sha256.Sum256(material)
	return hex.EncodeToString(digest[:]), nil
}

// advanceSubmission moves one submission as far as current Den and checkout
// state allow. explicit is true for a caller's submit: only then are a failed
// gate, a missing checkout, and a request Den refused before opening a round
// re-checked, so the background advance never re-polls a terminal outcome on
// its own.
func (s *Service) advanceSubmission(ctx context.Context, store SubmissionStore, record SubmissionRecord, explicit bool) (SubmissionReceipt, error) {
	recheck := explicit && (record.Phase == SubmissionGateFailed || record.Phase == SubmissionSourceMissing ||
		(record.Phase == SubmissionStale && record.ReviewRoundID == 0))
	if record.Phase.Terminal() && !recheck {
		if record.Phase == SubmissionRejected {
			code, message, _ := strings.Cut(record.Failure, ": ")
			return submissionReceipt(record), &SubmissionError{Code: code, Message: message}
		}
		return submissionReceipt(record), nil
	}
	den, ok := s.den.(SubmissionDenClient)
	if !ok {
		return s.submissionUnavailable(ctx, store, record, "review_submission_backend_unavailable", "the configured Den adapter does not support managed submission", true)
	}

	if record.ReviewRoundID == 0 {
		round, err := den.RequestReview(ctx, record.Request)
		if err != nil {
			var rejected *SubmissionError
			if errors.As(err, &rejected) && !rejected.Retryable {
				message := rejected.Error()
				updated, storeErr := s.transitionSubmission(ctx, store, record, SubmissionTransition{Phase: SubmissionRejected, Failure: &message})
				if storeErr != nil {
					return SubmissionReceipt{}, storeErr
				}
				return submissionReceipt(updated), rejected
			}
			if errors.Is(err, ErrStaleRound) {
				return s.submissionStale(ctx, store, record, err.Error())
			}
			// A task Den will not open a round for (for example one already
			// done) stays that way; retrying it every pass only floods Den.
			if errors.Is(err, ErrTaskNotReviewable) {
				return s.submissionStale(ctx, store, record, "Den task is no longer reviewable: "+err.Error())
			}
			return s.submissionUnavailable(ctx, store, record, "den_request_review_unavailable", err.Error(), true)
		}
		if round.ID <= 0 {
			return s.submissionUnavailable(ctx, store, record, "den_request_review_invalid", "Den request_review returned no review round", false)
		}
		record, err = s.transitionSubmission(ctx, store, record, SubmissionTransition{
			Phase:         SubmissionRoundRecorded,
			ReviewRoundID: &round.ID,
			Failure:       emptyStringPtr(),
		})
		if err != nil {
			return SubmissionReceipt{}, err
		}
	}

	// Reconcile authority before any gate registration/retry. A response may
	// have been lost while a human or direct reviewer completed this round.
	task, err := den.GetTaskContext(ctx, TaskKey{ProjectID: record.Request.ProjectID, TaskID: record.Request.TaskID})
	if err != nil {
		return s.submissionUnavailable(ctx, store, record, "den_task_context_unavailable", err.Error(), true)
	}
	if task.CurrentReviewRoundID != record.ReviewRoundID || task.CurrentReviewVerdict != "" || task.Status == "done" || task.Status == "cancelled" {
		return s.submissionStale(ctx, store, record, "Den review round was decided, superseded, or its task was closed")
	}

	gate := record.Gate
	if len(record.Request.RequiredChecks) == 0 {
		gate = noRequiredChecksGate(record.Request)
		// A submission waiting for its checkout keeps source_pending, so its
		// grace period runs from when the wait began.
		if !sameGate(record.Gate, gate) || (record.Phase != SubmissionGatePassed && record.Phase != SubmissionSourcePending) {
			record, err = s.transitionSubmission(ctx, store, record, SubmissionTransition{
				Phase:   SubmissionGatePassed,
				Gate:    &gate,
				Failure: emptyStringPtr(),
			})
			if err != nil {
				return SubmissionReceipt{}, err
			}
		}
	} else if gate.Handle == "" || (explicit && gateRecheckable(record.Gate.Status)) {
		// Registering the same gate again asks Den to re-evaluate a failed or
		// timed-out gate, for example after a GitHub re-run.
		gate, err = den.WatchGitHubChecks(ctx, submissionGateRequest(record.Request))
		if err != nil {
			return s.submissionUnavailable(ctx, store, record, "den_watch_github_checks_unavailable", err.Error(), true)
		}
		if gate.Status == "" {
			return s.submissionUnavailable(ctx, store, record, "den_watch_github_checks_invalid", "Den watch_github_checks returned no gate status", false)
		}
		record, err = s.transitionSubmission(ctx, store, record, SubmissionTransition{
			Phase:   gatePhase(gate.Status),
			Gate:    &gate,
			Failure: emptyStringPtr(),
			Notices: gatePhaseNotices(record, gate, task.Title),
		})
		if err != nil {
			return SubmissionReceipt{}, err
		}
	} else if record.Gate.Status == "pending" || record.Phase == SubmissionGatePending || record.Phase == SubmissionRoundRecorded || record.Phase == SubmissionUnavailable {
		gate, err = den.GetGitHubCheckGate(ctx, submissionGateRequest(record.Request))
		if err != nil {
			return s.submissionUnavailable(ctx, store, record, "den_get_github_check_gate_unavailable", err.Error(), true)
		}
		if gate.Status == "" {
			return s.submissionUnavailable(ctx, store, record, "den_get_github_check_gate_invalid", "Den get_github_check_gate returned no gate status", false)
		}
		// CI that outlasts one gate timeout gets one more: the first timeout
		// re-registers the gate, which Den reopens as a new attempt with a
		// fresh deadline, instead of failing the submission. Only a second
		// timeout is reported. A failed re-registration leaves the submission
		// unavailable, so the next pass reads the timed-out gate again and
		// retries it.
		autoRecheck := gate.Status == "timed_out" && record.GateAutoRechecks == 0
		if autoRecheck {
			gate, err = den.WatchGitHubChecks(ctx, submissionGateRequest(record.Request))
			if err != nil {
				return s.submissionUnavailable(ctx, store, record, "den_watch_github_checks_unavailable", err.Error(), true)
			}
			if gate.Status == "" {
				return s.submissionUnavailable(ctx, store, record, "den_watch_github_checks_invalid", "Den watch_github_checks returned no gate status", false)
			}
		}
		if autoRecheck || gate.Status != record.Gate.Status || record.Phase == SubmissionUnavailable {
			noticeRecord := record
			if autoRecheck {
				noticeRecord.GateAutoRechecks++
			}
			record, err = s.transitionSubmission(ctx, store, record, SubmissionTransition{
				Phase:           gatePhase(gate.Status),
				Gate:            &gate,
				Failure:         emptyStringPtr(),
				Notices:         gatePhaseNotices(noticeRecord, gate, task.Title),
				GateAutoRecheck: autoRecheck,
			})
			if err != nil {
				return SubmissionReceipt{}, err
			}
		}
	}

	if gate.Status == "pending" && gate.NoCheckRuns && record.Phase == SubmissionGatePending &&
		!s.clock.Now().Before(record.UpdatedAt.Add(s.noRunsGrace)) {
		return s.submissionGateFailed(ctx, store, record, noCheckRunsGate(gate, record.Request, s.noRunsGrace), task.Title,
			"github has no check runs for this commit after "+s.noRunsGrace.String())
	}
	if gate.Status == "pending" {
		if record.Phase != SubmissionGatePending {
			record, err = s.transitionSubmission(ctx, store, record, SubmissionTransition{Phase: SubmissionGatePending, Gate: &gate, Failure: emptyStringPtr()})
			if err != nil {
				return SubmissionReceipt{}, err
			}
		}
		receipt := submissionReceipt(record)
		receipt.Retryable = true
		return receipt, nil
	}
	if gate.Status != "passed" {
		reason := gate.Status
		if reason == "" {
			reason = "unknown"
		}
		return s.submissionGateFailed(ctx, store, record, gate, task.Title, "github gate is "+reason)
	}
	if record.Phase != SubmissionGatePassed && record.Phase != SubmissionSourcePending {
		record, err = s.transitionSubmission(ctx, store, record, SubmissionTransition{Phase: SubmissionGatePassed, Gate: &gate, Failure: emptyStringPtr()})
		if err != nil {
			return SubmissionReceipt{}, err
		}
	}

	key := Key{
		ProjectID:     record.Request.ProjectID,
		TaskID:        record.Request.TaskID,
		ReviewRoundID: record.ReviewRoundID,
		CorrelationID: "crew-review-submission:" + record.ID,
	}
	current, err := s.den.GetReviewContext(ctx, key, record.Request.Repository)
	if err != nil {
		if errors.Is(err, ErrStaleRound) {
			return s.submissionStale(ctx, store, record, err.Error())
		}
		return s.submissionUnavailable(ctx, store, record, "den_review_context_unavailable", err.Error(), true)
	}
	if !current.ReviewableFor(key) {
		if current.NextState == "gate_pending" {
			return s.submissionUnavailable(ctx, store, record, "den_review_context_pending", "Den still reports the review gate as pending", true)
		}
		return s.submissionStale(ctx, store, record, "Den current review context is no longer source_review_ready")
	}
	if s.source != nil && current.Workspace != "" {
		has, sourceErr := s.source.HasCommit(ctx, current.Workspace, record.Request.CommitSHA)
		if sourceErr != nil || !has {
			return s.submissionSourcePending(ctx, store, record, gate, current.Workspace, sourceErr)
		}
	}
	job, _, err := s.admitRound(ctx, Admission{
		IdempotencyKey: "crew-review-round:" + record.Request.ProjectID + ":" + strconv.FormatInt(record.ReviewRoundID, 10),
		Key:            key,
		Reviewer:       record.Request.Reviewer,
		Workspace:      current.Workspace,
		Branch:         record.Request.Ref,
		Gate:           gate.admissionGate(),
		Source: &ReviewSource{
			Repository: record.Request.Repository, CommitSHA: record.Request.CommitSHA,
			Ref: record.Request.Ref, BaseCommit: record.Request.BaseCommit,
		},
	})
	if err != nil {
		return s.submissionUnavailable(ctx, store, record, "review_job_admission_failed", err.Error(), true)
	}
	jobID := job.ID
	record, err = s.transitionSubmission(ctx, store, record, SubmissionTransition{Phase: SubmissionJobAdmitted, JobID: &jobID, Gate: &gate, Failure: emptyStringPtr()})
	if err != nil {
		return SubmissionReceipt{}, err
	}
	return submissionReceipt(record), nil
}

// submissionSourcePending waits quietly for the checkout's repository to hold
// the submitted commit. It never produces a review verdict or a message to the
// submitter; after the grace period it records the typed source_missing
// infrastructure failure.
func (s *Service) submissionSourcePending(ctx context.Context, store SubmissionStore, record SubmissionRecord, gate GateEvidence, workspace string, checkErr error) (SubmissionReceipt, error) {
	message := "review checkout " + workspace + " does not have commit " + record.Request.CommitSHA + " yet; it is fetched in the background and checked again on the next pass"
	if checkErr != nil {
		message = "checking review checkout " + workspace + " for commit " + record.Request.CommitSHA + ": " + checkErr.Error()
	}
	var err error
	if record.Phase != SubmissionSourcePending {
		record, err = s.transitionSubmission(ctx, store, record, SubmissionTransition{Phase: SubmissionSourcePending, Gate: &gate, Failure: &message})
		if err != nil {
			return SubmissionReceipt{}, err
		}
	} else if !s.clock.Now().Before(record.UpdatedAt.Add(s.sourceGrace)) {
		message += " after " + s.sourceGrace.String()
		record, err = s.transitionSubmission(ctx, store, record, SubmissionTransition{Phase: SubmissionSourceMissing, Gate: &gate, Failure: &message})
		if err != nil {
			return SubmissionReceipt{}, err
		}
	}
	return submissionReceipt(record), nil
}

func gateRecheckable(status string) bool {
	return status == "failed" || status == "timed_out"
}

func submissionGateRequest(request SubmissionRequest) GateRequest {
	return GateRequest{ProjectID: request.ProjectID, TaskID: request.TaskID, Repository: request.Repository, CommitSHA: request.CommitSHA, Ref: request.Ref, RequiredChecks: request.RequiredChecks, RequestedBy: request.Reviewer}
}

// noRequiredChecksGate records the deliberate no-gate path in the same
// provider-neutral evidence shape as a Den GitHub gate. The public field is
// still required, but an empty list means this submission has no checks to
// watch; Den review context remains the authority before local job admission.
func noRequiredChecksGate(request SubmissionRequest) GateEvidence {
	return GateEvidence{
		Repository:     request.Repository,
		Ref:            request.Ref,
		CommitSHA:      request.CommitSHA,
		Status:         "passed",
		TerminalReason: "no_required_checks",
	}
}

// gatePhaseNotices attaches the gate-failure notices to whichever transition
// first records a failed gate, so they are written atomically with it.
// noCheckRunsGate is a gate still pending in Den after GitHub showed no check
// runs at all for the commit for the whole grace period. required_checks are
// GitHub check-run names, so none of them will arrive: a repository with no
// GitHub checks submits with required_checks [], and a name copied from a
// local test run never matches. The submission fails instead of waiting out
// Den's timeout twice.
func noCheckRunsGate(gate GateEvidence, request SubmissionRequest, grace time.Duration) GateEvidence {
	gate.Status = "failed"
	gate.TerminalReason = NoCheckRunsReason
	gate.FailedChecks = nil
	for _, name := range request.RequiredChecks {
		gate.FailedChecks = append(gate.FailedChecks, GateCheck{Name: name, Conclusion: "never ran"})
	}
	gate.FailureSummary = "GitHub has had no check runs for this commit for " + grace.String() + ". " +
		"required_checks must be names of GitHub check runs on the commit; results of tests run elsewhere are not checks. " +
		"If the repository runs no GitHub checks, submit again with required_checks [] and give local results in review_summary_md."
	return gate
}

// NoCheckRunsReason is the terminal reason of a gate crew-review failed
// because GitHub never had a check run for the commit.
const NoCheckRunsReason = "no_check_runs"

func gatePhaseNotices(record SubmissionRecord, gate GateEvidence, taskTitle string) []*Notice {
	if gatePhase(gate.Status) != SubmissionGateFailed {
		return nil
	}
	return gateFailedNotices(record, gate, taskTitle)
}

// gateFailedNotices are the outbox notices for one failed gate evaluation:
// the submitter's notice, and for a final timeout a Den task-thread note.
// Each has a stable operation ID, so recording them again is a no-op.
func gateFailedNotices(record SubmissionRecord, gate GateEvidence, taskTitle string) []*Notice {
	return []*Notice{gateFailedNotice(record, gate, taskTitle), gateTimedOutTaskNote(record, gate, taskTitle)}
}

func gatePhase(status string) SubmissionPhase {
	if status == "pending" {
		return SubmissionGatePending
	}
	if status == "passed" {
		return SubmissionGatePassed
	}
	return SubmissionGateFailed
}

func (s *Service) transitionSubmission(ctx context.Context, store SubmissionStore, record SubmissionRecord, transition SubmissionTransition) (SubmissionRecord, error) {
	updated, err := store.TransitionSubmission(ctx, record.ID, record.Phase, transition)
	if errors.Is(err, ErrSubmissionChanged) {
		return store.GetSubmission(ctx, record.ID)
	}
	return updated, err
}

func (s *Service) submissionUnavailable(ctx context.Context, store SubmissionStore, record SubmissionRecord, code, message string, retryable bool) (SubmissionReceipt, error) {
	message = strings.TrimSpace(message)
	updated, err := s.transitionSubmission(ctx, store, record, SubmissionTransition{Phase: SubmissionUnavailable, Failure: &message})
	if err != nil {
		return SubmissionReceipt{}, err
	}
	receipt := submissionReceipt(updated)
	receipt.OK = false
	receipt.Retryable = retryable
	receipt.ErrorCode = code
	receipt.Error = message
	receipt.Summary = message
	return receipt, nil
}

func (s *Service) submissionStale(ctx context.Context, store SubmissionStore, record SubmissionRecord, message string) (SubmissionReceipt, error) {
	message = strings.TrimSpace(message)
	updated, err := s.transitionSubmission(ctx, store, record, SubmissionTransition{Phase: SubmissionStale, Failure: &message})
	if err != nil {
		return SubmissionReceipt{}, err
	}
	receipt := submissionReceipt(updated)
	receipt.OK = false
	receipt.ErrorCode = "stale_review_round"
	receipt.Error = message
	receipt.Summary = message
	return receipt, nil
}

func (s *Service) submissionGateFailed(ctx context.Context, store SubmissionStore, record SubmissionRecord, gate GateEvidence, taskTitle, message string) (SubmissionReceipt, error) {
	updated, err := s.transitionSubmission(ctx, store, record, SubmissionTransition{Phase: SubmissionGateFailed, Gate: &gate, Failure: &message, Notices: gateFailedNotices(record, gate, taskTitle)})
	if err != nil {
		return SubmissionReceipt{}, err
	}
	receipt := submissionReceipt(updated)
	receipt.OK = false
	receipt.ErrorCode = "github_gate_failed"
	receipt.Error = message
	receipt.Summary = message
	return receipt, nil
}

func submissionReceipt(record SubmissionRecord) SubmissionReceipt {
	receipt := SubmissionReceipt{
		Schema:          submissionSchema,
		SchemaVersion:   1,
		OK:              record.Phase != SubmissionGateFailed && record.Phase != SubmissionStale && record.Phase != SubmissionUnavailable && record.Phase != SubmissionSourceMissing,
		SubmissionID:    record.ID,
		ProjectID:       record.Request.ProjectID,
		TaskID:          record.Request.TaskID,
		Repository:      record.Request.Repository,
		CommitSHA:       record.Request.CommitSHA,
		Ref:             record.Request.Ref,
		RequiredChecks:  append([]string(nil), record.Request.RequiredChecks...),
		BaseCommit:      record.Request.BaseCommit,
		SupersedesRound: record.Request.SupersedesRound,
		Reviewer:        record.Request.Reviewer,
		Phase:           record.Phase,
		ReviewRoundID:   record.ReviewRoundID,
		JobID:           record.JobID,
		Error:           record.Failure,
		Summary:         submissionSummary(record),
	}
	if record.Gate.Handle != "" {
		receipt.GateID = record.Gate.Handle
	}
	receipt.GateStatus = record.Gate.Status
	receipt.GateTerminalReason = record.Gate.TerminalReason
	if receipt.GateTerminalReason == "" && record.Gate.Status != "" && record.Gate.Status != "pending" && record.Gate.Status != "passed" {
		receipt.GateTerminalReason = record.Gate.Status
	}
	if receipt.Error == "" && record.Gate.FailureSummary != "" {
		receipt.Error = record.Gate.FailureSummary
	}
	switch record.Phase {
	case SubmissionRejected:
		receipt.OK = false
		receipt.ErrorCode, _, _ = strings.Cut(record.Failure, ": ")
		receipt.Summary = record.Failure
	case SubmissionGateFailed:
		receipt.OK = false
		receipt.Retryable = false
		receipt.ErrorCode = "github_gate_failed"
		receipt.Summary = firstNonEmpty(record.Failure, submissionSummary(record))
	case SubmissionStale:
		receipt.OK = false
		receipt.Retryable = false
		receipt.ErrorCode = "stale_review_round"
		receipt.Summary = firstNonEmpty(record.Failure, submissionSummary(record))
	case SubmissionSourcePending:
		receipt.Retryable = true
	case SubmissionSourceMissing:
		receipt.OK = false
		receipt.Retryable = false
		receipt.ErrorCode = "checkout_missing_commit"
		receipt.Summary = firstNonEmpty(record.Failure, submissionSummary(record))
	case SubmissionJobAdmitted:
		receipt.OK = true
		receipt.Retryable = false
	}
	return receipt
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func submissionSummary(record SubmissionRecord) string {
	switch record.Phase {
	case SubmissionAccepted, SubmissionRoundRecorded:
		return "Review submission is waiting for Den review setup."
	case SubmissionUnavailable:
		return "Review submission is temporarily unavailable; crew-review keeps retrying it."
	case SubmissionGatePending:
		return "Review submission is waiting for the GitHub check gate; crew-review admits the reviewer when it passes."
	case SubmissionSourcePending:
		return "Review submission is waiting for the review checkout to contain the submitted commit."
	case SubmissionSourceMissing:
		return "Review submission stopped because the review checkout never contained the submitted commit; pull the checkout and submit again."
	case SubmissionGatePassed, SubmissionJobAdmitted:
		return "Review submission was admitted to the local review job queue."
	case SubmissionGateFailed:
		return "Review submission stopped because the GitHub check gate did not pass; after a re-run or fix, submit again to re-check it."
	case SubmissionStale:
		return "Review submission stopped because its Den review round is stale."
	default:
		return "Review submission state recorded."
	}
}

func reviewRequestNotes(request SubmissionRequest) string {
	notes := request.ReviewSummary
	notes += "\n\nManaged submission source: " + request.Repository + " @ " + request.CommitSHA + " (" + request.Ref + ")."
	if request.BaseCommit != "" {
		notes += " Diff base: " + request.BaseCommit + "."
	}
	return notes
}

func emptyStringPtr() *string {
	value := ""
	return &value
}

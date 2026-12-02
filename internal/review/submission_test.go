package review

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const submissionTestSHA = "0123456789abcdef0123456789abcdef01234567"

type resolvingSubmissionDen struct {
	*submissionDen
	source ReviewSource
	err    error
	calls  int
}

func (d *resolvingSubmissionDen) ResolveSubmissionSource(context.Context, SubmissionRequest) (ReviewSource, error) {
	d.calls++
	return d.source, d.err
}

func TestSubmitTaskForReviewRecordsAutomaticallyResolvedSHAs(t *testing.T) {
	request := submissionRequestForTest()
	den := &resolvingSubmissionDen{submissionDen: &submissionDen{}, source: ReviewSource{CommitSHA: request.CommitSHA, BaseCommit: request.BaseCommit}}
	service, store, _ := submissionFixture(t, den)
	defer store.Close()
	request.CommitSHA, request.BaseCommit = "", ""
	request.RequiredChecks = []string{}
	receipt, _, err := service.SubmitTaskForReview(context.Background(), request)
	if err != nil || !receipt.OK || receipt.CommitSHA != den.source.CommitSHA || receipt.BaseCommit != den.source.BaseCommit || den.calls != 1 {
		t.Fatalf("receipt=%+v err=%v resolver calls=%d", receipt, err, den.calls)
	}
	den.err = &SubmissionError{Code: "task_commits_not_found", Message: "no matching task"}
	_, _, err = service.SubmitTaskForReview(context.Background(), request)
	if err == nil || den.requestCalls != 1 {
		t.Fatalf("derivation refusal err=%v rounds=%d", err, den.requestCalls)
	}
}

func TestSubmitTaskForReviewRefusesBadRangeWithoutGateAndDoesNotRetryIt(t *testing.T) {
	for _, code := range []string{"unknown_commit", "base_not_ancestor", "round_not_supersedable"} {
		t.Run(code, func(t *testing.T) {
			den := &submissionDen{requestErr: &SubmissionError{Code: code, Message: "Bad source"}}
			service, store, _ := submissionFixture(t, den)
			defer store.Close()
			request := submissionRequestForTest()
			for range 2 {
				receipt, _, err := service.SubmitTaskForReview(context.Background(), request)
				var rejected *SubmissionError
				if !errors.As(err, &rejected) || rejected.Code != code || receipt.OK || receipt.ReviewRoundID != 0 {
					t.Fatalf("receipt=%+v err=%v", receipt, err)
				}
			}
			if den.requestCalls != 1 || den.watchCalls != 0 {
				t.Fatalf("requests=%d gates=%d", den.requestCalls, den.watchCalls)
			}
			if pending, err := store.ListUnfinishedSubmissions(context.Background()); err != nil || len(pending) != 0 {
				t.Fatalf("pending=%+v err=%v", pending, err)
			}
		})
	}
}

type submissionDen struct {
	mu sync.Mutex

	roundID     int64
	watchGate   GateEvidence
	readGates   []GateEvidence
	contextNext string
	taskContext *TaskContext
	taskErr     error

	requestCalls int
	watchCalls   int
	readCalls    int
	contextCalls int
	lastRequest  SubmissionRequest

	requestErr error
	watchErr   error
	readErr    error
	contextErr error
}

func (d *submissionDen) GetTaskContext(_ context.Context, key TaskKey) (TaskContext, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.taskErr != nil {
		return TaskContext{}, d.taskErr
	}
	if d.taskContext != nil {
		return *d.taskContext, nil
	}
	return TaskContext{ProjectID: key.ProjectID, TaskID: key.TaskID, Status: "review", CurrentReviewRoundID: d.roundID}, nil
}

func (d *submissionDen) GetReviewContext(_ context.Context, key Key, _ string) (Context, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.contextCalls++
	if d.contextErr != nil {
		return Context{}, d.contextErr
	}
	next := d.contextNext
	if next == "" {
		next = "source_review_ready"
	}
	return Context{Key: key, NextState: next, Workspace: "/repo"}, nil
}

func (*submissionDen) FinalizeReview(_ context.Context, finalization Finalization) (Receipt, error) {
	return Receipt{Verdict: finalization.Completion.Verdict}, nil
}

func (d *submissionDen) RequestReview(_ context.Context, request SubmissionRequest) (ReviewRoundRef, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requestCalls++
	d.lastRequest = request
	if d.requestErr != nil {
		return ReviewRoundRef{}, d.requestErr
	}
	if d.roundID == 0 {
		d.roundID = 7
	}
	return ReviewRoundRef{ID: d.roundID, ProjectID: request.ProjectID, TaskID: request.TaskID}, nil
}

func (d *submissionDen) WatchGitHubChecks(_ context.Context, _ GateRequest) (GateEvidence, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.watchCalls++
	if d.watchErr != nil {
		return GateEvidence{}, d.watchErr
	}
	return d.watchGate, nil
}

func (d *submissionDen) GetGitHubCheckGate(_ context.Context, _ GateRequest) (GateEvidence, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.readCalls++
	if d.readErr != nil {
		return GateEvidence{}, d.readErr
	}
	if len(d.readGates) > 0 {
		gate := d.readGates[0]
		d.readGates = d.readGates[1:]
		return gate, nil
	}
	return d.watchGate, nil
}

func submissionRequestForTest() SubmissionRequest {
	return SubmissionRequest{
		ProjectID:      "dsh-crew",
		TaskID:         7416,
		Repository:     "owner/repo",
		CommitSHA:      submissionTestSHA,
		Ref:            "main",
		RequiredChecks: []string{"lint", "go test ./...", "lint"},
		BaseCommit:     "fedcba9876543210fedcba9876543210fedcba98",
		ReviewSummary:  "Implemented the managed review handoff.",
		Reviewer:       "@reviewer",
	}
}

func submissionFixture(t *testing.T, den DenReviewClient) (*Service, *SQLiteStore, *fakeRuntime) {
	t.Helper()
	store, err := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "review.db"), nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &fakeRuntime{}
	service, err := New(store, den, runtime, "review profile")
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	return service, store, runtime
}

func TestSubmitTaskForReviewPendingThenPassReplaysAndAdmitsOneJob(t *testing.T) {
	den := &submissionDen{
		watchGate: GateEvidence{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "pending", Handle: "41"},
		readGates: []GateEvidence{{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "passed", Handle: "41", TerminalReason: "checks_passed"}},
	}
	service, store, _ := submissionFixture(t, den)
	defer store.Close()
	request := submissionRequestForTest()

	first, replayed, err := service.SubmitTaskForReview(context.Background(), request)
	if err != nil || replayed || !first.OK || !first.Retryable || first.Phase != SubmissionGatePending || first.ReviewRoundID != 7 {
		t.Fatalf("pending receipt=%+v replayed=%v err=%v", first, replayed, err)
	}
	if den.requestCalls != 1 || den.watchCalls != 1 || den.readCalls != 0 {
		t.Fatalf("initial Den calls request=%d watch=%d read=%d", den.requestCalls, den.watchCalls, den.readCalls)
	}
	if den.lastRequest.ReviewSummary != request.ReviewSummary || den.lastRequest.CommitSHA != request.CommitSHA {
		t.Fatalf("request passed to Den=%+v", den.lastRequest)
	}

	second, replayed, err := service.SubmitTaskForReview(context.Background(), request)
	if err != nil || !replayed || !second.OK || second.Retryable || second.Phase != SubmissionJobAdmitted || second.JobID == "" {
		t.Fatalf("passed receipt=%+v replayed=%v err=%v", second, replayed, err)
	}
	if den.requestCalls != 1 || den.watchCalls != 1 || den.readCalls != 1 || den.contextCalls != 1 {
		t.Fatalf("retry Den calls request=%d watch=%d read=%d context=%d", den.requestCalls, den.watchCalls, den.readCalls, den.contextCalls)
	}

	third, replayed, err := service.SubmitTaskForReview(context.Background(), request)
	if err != nil || !replayed || third.SubmissionID != second.SubmissionID || third.JobID != second.JobID {
		t.Fatalf("terminal replay=%+v replayed=%v err=%v", third, replayed, err)
	}
	var jobs int
	if err := store.db.QueryRowContext(context.Background(), `SELECT count(*) FROM crew_review_jobs`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 1 {
		t.Fatalf("job count=%d, want one job for one review round", jobs)
	}

	request.ReviewSummary = "Changed facts must not silently reuse the submission."
	if _, _, err := service.SubmitTaskForReview(context.Background(), request); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed submission error=%v, want conflict", err)
	}
}

func TestSubmitTaskForReviewWithoutRequiredChecksRecordsPassedEvidenceAndAdmitsOneJob(t *testing.T) {
	den := &submissionDen{
		watchGate: GateEvidence{Status: "failed", Handle: "must-not-be-used"},
	}
	service, store, _ := submissionFixture(t, den)
	defer store.Close()
	request := submissionRequestForTest()
	request.RequiredChecks = []string{}

	first, replayed, err := service.SubmitTaskForReview(context.Background(), request)
	if err != nil || replayed || !first.OK || first.Phase != SubmissionJobAdmitted || first.JobID == "" {
		t.Fatalf("no-checks receipt=%+v replayed=%v err=%v", first, replayed, err)
	}
	if first.GateStatus != "passed" || first.GateTerminalReason != "no_required_checks" {
		t.Fatalf("no-checks gate evidence = status=%q terminal_reason=%q", first.GateStatus, first.GateTerminalReason)
	}
	if den.requestCalls != 1 || den.watchCalls != 0 || den.readCalls != 0 || den.contextCalls != 1 {
		t.Fatalf("no-checks Den calls request=%d watch=%d read=%d context=%d", den.requestCalls, den.watchCalls, den.readCalls, den.contextCalls)
	}

	second, replayed, err := service.SubmitTaskForReview(context.Background(), request)
	if err != nil || !replayed || second.SubmissionID != first.SubmissionID || second.JobID != first.JobID {
		t.Fatalf("no-checks replay receipt=%+v replayed=%v err=%v", second, replayed, err)
	}
	if den.requestCalls != 1 || den.watchCalls != 0 || den.readCalls != 0 || den.contextCalls != 1 {
		t.Fatalf("no-checks replay made Den gate calls request=%d watch=%d read=%d context=%d", den.requestCalls, den.watchCalls, den.readCalls, den.contextCalls)
	}
	var jobs int
	if err := store.db.QueryRowContext(context.Background(), `SELECT count(*) FROM crew_review_jobs`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 1 {
		t.Fatalf("no-checks job count=%d, want one", jobs)
	}
}

func TestManagedRereviewAdmissionRefreshesIdleAffinityButReplayDoesNot(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC)}
	store, err := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "review.db"), clock, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	den := &submissionDen{roundID: 7}
	runtime := &fakeRuntime{completion: changesRequestedCompletion()}
	service, err := New(store, den, runtime, "review profile", WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	firstRequest := submissionRequestForTest()
	firstRequest.RequiredChecks = nil
	first, replayed, err := service.SubmitTaskForReview(context.Background(), firstRequest)
	if err != nil || replayed || first.Phase != SubmissionJobAdmitted || first.JobID == "" {
		t.Fatalf("first receipt=%+v replayed=%v err=%v", first, replayed, err)
	}
	if _, err := service.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, err := service.Snapshot(context.Background(), 5)
	if err != nil || len(before.Retained) != 1 {
		t.Fatalf("first affinity=%+v err=%v", before, err)
	}
	if want := clock.Now().Add(12 * time.Hour); !before.Retained[0].ExpiresAt.Equal(want) {
		t.Fatalf("first expiry=%s want %s", before.Retained[0].ExpiresAt, want)
	}

	clock.Advance(time.Hour)
	den.roundID = 8
	secondRequest := firstRequest
	secondRequest.CommitSHA = "fedcba9876543210fedcba9876543210fedcba98"
	second, replayed, err := service.SubmitTaskForReview(context.Background(), secondRequest)
	if err != nil || replayed || second.Phase != SubmissionJobAdmitted || second.JobID == "" || second.JobID == first.JobID {
		t.Fatalf("rereview receipt=%+v replayed=%v err=%v", second, replayed, err)
	}
	refreshed, err := service.Snapshot(context.Background(), 5)
	if err != nil || len(refreshed.Retained) != 1 {
		t.Fatalf("refreshed affinity=%+v err=%v", refreshed, err)
	}
	wantExpiry := clock.Now().Add(12 * time.Hour)
	if !refreshed.Retained[0].ExpiresAt.Equal(wantExpiry) {
		t.Fatalf("rereview expiry=%s want %s", refreshed.Retained[0].ExpiresAt, wantExpiry)
	}

	clock.Advance(time.Hour)
	replayedReceipt, replayed, err := service.SubmitTaskForReview(context.Background(), secondRequest)
	if err != nil || !replayed || replayedReceipt.JobID != second.JobID {
		t.Fatalf("rereview replay=%+v replayed=%v err=%v", replayedReceipt, replayed, err)
	}
	afterReplay, err := service.Snapshot(context.Background(), 5)
	if err != nil || len(afterReplay.Retained) != 1 {
		t.Fatalf("replay affinity=%+v err=%v", afterReplay, err)
	}
	if !afterReplay.Retained[0].ExpiresAt.Equal(wantExpiry) {
		t.Fatalf("replay refreshed expiry=%s want %s", afterReplay.Retained[0].ExpiresAt, wantExpiry)
	}
}

func TestSubmitTaskForReviewGateFailureRechecksOnlyOnResubmission(t *testing.T) {
	den := &submissionDen{watchGate: GateEvidence{
		Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "failed", Handle: "42",
		TerminalReason: "required_checks_missing", FailureSummary: "lint was not observed",
	}}
	service, store, runtime := submissionFixture(t, den)
	defer store.Close()
	receipt, replayed, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || replayed || receipt.OK || receipt.Phase != SubmissionGateFailed || receipt.ErrorCode != "github_gate_failed" || receipt.GateTerminalReason != "required_checks_missing" {
		t.Fatalf("failure receipt=%+v replayed=%v err=%v", receipt, replayed, err)
	}
	if receipt.Error == "" || runtime.acquired != 0 || den.contextCalls != 0 {
		t.Fatalf("failure receipt/error or runtime state receipt=%+v acquired=%d contexts=%d", receipt, runtime.acquired, den.contextCalls)
	}

	if _, err := service.AdvanceSubmissions(context.Background()); err != nil || den.watchCalls != 1 {
		t.Fatalf("background advance re-polled a failed gate: calls=%d err=%v", den.watchCalls, err)
	}

	stillFailing, replayed, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || !replayed || stillFailing.SubmissionID != receipt.SubmissionID || stillFailing.ErrorCode != "github_gate_failed" || stillFailing.Retryable || den.watchCalls != 2 {
		t.Fatalf("still-failing resubmission=%+v replayed=%v calls=%d err=%v", stillFailing, replayed, den.watchCalls, err)
	}

	den.mu.Lock()
	den.watchGate = GateEvidence{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "passed", Handle: "42", TerminalReason: "checks_passed"}
	den.mu.Unlock()
	recovered, _, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || !recovered.OK || recovered.Phase != SubmissionJobAdmitted || recovered.JobID == "" || recovered.SubmissionID != receipt.SubmissionID {
		t.Fatalf("recovered resubmission=%+v err=%v", recovered, err)
	}
}

func TestAdvanceSubmissionsAdmitsPendingGateWithoutCallerRetry(t *testing.T) {
	den := &submissionDen{
		watchGate: GateEvidence{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "pending", Handle: "41"},
		readGates: []GateEvidence{
			{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "pending", Handle: "41"},
			{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "passed", Handle: "41", TerminalReason: "checks_passed"},
		},
	}
	path := filepath.Join(t.TempDir(), "review.db")
	store, err := OpenSQLite(context.Background(), path, nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	service, err := New(store, den, &fakeRuntime{}, "review profile")
	if err != nil {
		t.Fatal(err)
	}
	first, _, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || first.Phase != SubmissionGatePending {
		t.Fatalf("first receipt=%+v err=%v", first, err)
	}
	if examined, err := service.AdvanceSubmissions(context.Background()); err != nil || !examined {
		t.Fatalf("first advance examined=%v err=%v", examined, err)
	}
	if record, err := store.GetSubmission(context.Background(), first.SubmissionID); err != nil || record.Phase != SubmissionGatePending {
		t.Fatalf("still-pending record=%+v err=%v", record, err)
	}

	// The pending submission survives a restart and is admitted by the
	// background advance alone.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenSQLite(context.Background(), path, nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err = New(store, den, &fakeRuntime{}, "review profile")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.AdvanceSubmissions(context.Background()); err != nil {
		t.Fatal(err)
	}
	record, err := store.GetSubmission(context.Background(), first.SubmissionID)
	if err != nil || record.Phase != SubmissionJobAdmitted || record.JobID == "" {
		t.Fatalf("advanced record=%+v err=%v", record, err)
	}
	if examined, err := service.AdvanceSubmissions(context.Background()); err != nil || examined {
		t.Fatalf("finished submission still listed: examined=%v err=%v", examined, err)
	}
}

func TestSubmitTaskForReviewRevisesSummaryBeforeJobAdmission(t *testing.T) {
	den := &submissionDen{
		watchGate: GateEvidence{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "pending", Handle: "41"},
	}
	service, store, _ := submissionFixture(t, den)
	defer store.Close()
	request := submissionRequestForTest()
	first, _, err := service.SubmitTaskForReview(context.Background(), request)
	if err != nil || first.Phase != SubmissionGatePending || den.requestCalls != 1 {
		t.Fatalf("first receipt=%+v requests=%d err=%v", first, den.requestCalls, err)
	}

	request.ReviewSummary = "Corrected summary: the change also covers retries."
	revised, replayed, err := service.SubmitTaskForReview(context.Background(), request)
	if err != nil || !replayed || revised.SubmissionID != first.SubmissionID || revised.Phase != SubmissionGatePending {
		t.Fatalf("revised receipt=%+v replayed=%v err=%v", revised, replayed, err)
	}
	if den.requestCalls != 2 || den.lastRequest.ReviewSummary != request.ReviewSummary {
		t.Fatalf("revised summary did not reach a new Den round: requests=%d last=%q", den.requestCalls, den.lastRequest.ReviewSummary)
	}

	request.Ref = "release"
	if _, _, err := service.SubmitTaskForReview(context.Background(), request); err != nil {
		t.Fatalf("a different target is a new submission, got %v", err)
	}
}

type fakeSourceChecker struct {
	mu       sync.Mutex
	contains bool
	calls    int
}

func (f *fakeSourceChecker) HasCommit(context.Context, string, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.contains, nil
}

func TestSubmissionWaitsForCheckoutThenReportsSourceMissing(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)}
	store, err := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "review.db"), clock, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	den := &submissionDen{watchGate: GateEvidence{Status: "passed", Handle: "43", TerminalReason: "checks_passed"}}
	source := &fakeSourceChecker{}
	runtime := &fakeRuntime{}
	service, err := New(store, den, runtime, "review profile", WithClock(clock), WithSourceChecker(source, 10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	pending, _, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || !pending.OK || !pending.Retryable || pending.Phase != SubmissionSourcePending || pending.JobID != "" {
		t.Fatalf("pending receipt=%+v err=%v", pending, err)
	}
	clock.now = clock.now.Add(5 * time.Minute)
	if _, err := service.AdvanceSubmissions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if record, _ := store.GetSubmission(context.Background(), pending.SubmissionID); record.Phase != SubmissionSourcePending {
		t.Fatalf("submission left source_pending inside the grace period: %+v", record)
	}
	clock.now = clock.now.Add(6 * time.Minute)
	if _, err := service.AdvanceSubmissions(context.Background()); err != nil {
		t.Fatal(err)
	}
	missing, err := store.GetSubmission(context.Background(), pending.SubmissionID)
	if err != nil || missing.Phase != SubmissionSourceMissing {
		t.Fatalf("submission after grace=%+v err=%v", missing, err)
	}
	if receipt := submissionReceipt(missing); receipt.OK || receipt.ErrorCode != "checkout_missing_commit" || receipt.Retryable {
		t.Fatalf("source_missing receipt=%+v", receipt)
	}
	if runtime.acquired != 0 {
		t.Fatalf("reviewer started without the commit: %d", runtime.acquired)
	}

	source.mu.Lock()
	source.contains = true
	source.mu.Unlock()
	admitted, _, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || admitted.Phase != SubmissionJobAdmitted || admitted.JobID == "" {
		t.Fatalf("resubmission after pull=%+v err=%v", admitted, err)
	}
	job, err := store.Get(context.Background(), admitted.JobID)
	if err != nil || job.Admission.Source == nil || job.Admission.Source.CommitSHA != submissionTestSHA || job.Admission.Source.BaseCommit == "" {
		t.Fatalf("admitted job source=%+v err=%v", job.Admission.Source, err)
	}
}

func TestReviewerPromptNamesSubmittedRange(t *testing.T) {
	key := Key{ProjectID: "dsh-crew", TaskID: 7416, ReviewRoundID: 7, CorrelationID: "c"}
	prompt := reviewerPrompt(key, nil, "", &ReviewSource{
		Repository: "owner/repo", CommitSHA: submissionTestSHA, Ref: "main", BaseCommit: "fedcba9876543210fedcba9876543210fedcba98",
	})
	if !strings.Contains(prompt, "git diff fedcba9876543210fedcba9876543210fedcba98.."+submissionTestSHA) || !strings.Contains(prompt, "Judge only this range") ||
		!strings.Contains(prompt, "git show "+submissionTestSHA+":<path>") || !strings.Contains(prompt, "working tree may be at a different commit") {
		t.Fatalf("prompt does not name the range:\n%s", prompt)
	}
	if strings.Contains(reviewerPrompt(key, nil, "", nil), "Change under review") {
		t.Fatal("prompt without a source named a change")
	}
}

func TestSubmitTaskForReviewUnavailableBackendIsActionableAndRetryable(t *testing.T) {
	service, store, _ := submissionFixture(t, &fakeDen{contexts: map[int64]Context{}, receipts: map[int64]Receipt{}})
	defer store.Close()
	receipt, replayed, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || replayed || receipt.OK || !receipt.Retryable || receipt.ErrorCode != "review_submission_backend_unavailable" || receipt.Phase != SubmissionUnavailable {
		t.Fatalf("unavailable receipt=%+v replayed=%v err=%v", receipt, replayed, err)
	}
}

func TestSubmitTaskForReviewStaleRoundDoesNotAdmitJob(t *testing.T) {
	den := &submissionDen{
		watchGate:   GateEvidence{Status: "passed", Handle: "43", TerminalReason: "checks_passed"},
		contextNext: "review_finalized",
	}
	service, store, runtime := submissionFixture(t, den)
	defer store.Close()
	receipt, _, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || receipt.OK || receipt.Phase != SubmissionStale || receipt.ErrorCode != "stale_review_round" {
		t.Fatalf("stale receipt=%+v err=%v", receipt, err)
	}
	if runtime.acquired != 0 {
		t.Fatalf("stale submission acquired runtime=%d", runtime.acquired)
	}
	replayedReceipt, replayed, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || !replayed || replayedReceipt.ErrorCode != "stale_review_round" || replayedReceipt.Retryable || replayedReceipt.Summary != receipt.Summary {
		t.Fatalf("stale replay receipt=%+v replayed=%v err=%v", replayedReceipt, replayed, err)
	}
}

func TestAdvanceSubmissionsRetiresTaskDenNoLongerReviews(t *testing.T) {
	den := &submissionDen{requestErr: errors.New("Den MCP request_review: connection refused")}
	service, store, runtime := submissionFixture(t, den)
	defer store.Close()
	first, _, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || first.Phase != SubmissionUnavailable || !first.Retryable {
		t.Fatalf("first receipt=%+v err=%v", first, err)
	}

	// The task was finished elsewhere before any round was opened, so Den now
	// refuses the request. One background pass retires the submission and
	// later passes neither list it nor ask Den again.
	den.mu.Lock()
	den.requestErr = fmt.Errorf("%w: task_not_reviewable: task is not reviewable for packet kind: done", ErrTaskNotReviewable)
	den.mu.Unlock()
	if examined, err := service.AdvanceSubmissions(context.Background()); err != nil || !examined {
		t.Fatalf("advance examined=%v err=%v", examined, err)
	}
	record, err := store.GetSubmission(context.Background(), first.SubmissionID)
	if err != nil || record.Phase != SubmissionStale || record.ReviewRoundID != 0 || !strings.Contains(record.Failure, "task_not_reviewable") {
		t.Fatalf("retired record=%+v err=%v", record, err)
	}
	if examined, err := service.AdvanceSubmissions(context.Background()); err != nil || examined {
		t.Fatalf("stale submission still listed: examined=%v err=%v", examined, err)
	}
	den.mu.Lock()
	calls := den.requestCalls
	den.mu.Unlock()
	if calls != 2 || runtime.acquired != 0 {
		t.Fatalf("request_review calls=%d acquired=%d, want 2 and 0", calls, runtime.acquired)
	}
	replay, replayed, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || !replayed || replay.OK || replay.Retryable || replay.ErrorCode != "stale_review_round" {
		t.Fatalf("replay receipt=%+v replayed=%v err=%v", replay, replayed, err)
	}

	// A caller who submitted too early, for example while the task was still
	// planned, resubmits the same envelope once Den will review it.
	den.mu.Lock()
	den.requestErr = nil
	den.mu.Unlock()
	resubmitted, replayed, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || !replayed || resubmitted.Phase == SubmissionStale || resubmitted.ReviewRoundID != 7 {
		t.Fatalf("resubmitted receipt=%+v replayed=%v err=%v", resubmitted, replayed, err)
	}
}

func TestAdmitRoundConcurrentDistinctKeysShareOneRoundJob(t *testing.T) {
	store, err := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "review.db"), nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	key := Key{ProjectID: "dsh-crew", TaskID: 7416, ReviewRoundID: 7, CorrelationID: "submission"}
	base := Admission{Key: key, Reviewer: "@reviewer", Workspace: "/repo", Branch: "main", Gate: GateEvidence{CommitSHA: submissionTestSHA, Status: "passed", Handle: "41"}}
	start := make(chan struct{})
	type result struct {
		job      Job
		replayed bool
		err      error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		admission := base
		admission.IdempotencyKey = "distinct-submission-" + string(rune('a'+i))
		go func() {
			<-start
			job, replayed, callErr := store.AdmitRound(context.Background(), admission)
			results <- result{job: job, replayed: replayed, err: callErr}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("concurrent admission errors: first=%v second=%v", first.err, second.err)
	}
	if first.job.ID == "" || first.job.ID != second.job.ID || first.replayed == second.replayed {
		t.Fatalf("concurrent admissions first=%+v second=%+v, want one durable winner and one replay", first, second)
	}
	var jobs int
	if err := store.db.QueryRowContext(context.Background(), `SELECT count(*) FROM crew_review_jobs`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if jobs != 1 {
		t.Fatalf("job count=%d, want one job for one review round", jobs)
	}
}

func TestSubmitTaskForReviewRejectsInvalidExactSHA(t *testing.T) {
	den := &submissionDen{}
	service, store, _ := submissionFixture(t, den)
	defer store.Close()
	request := submissionRequestForTest()
	request.CommitSHA = "latest"
	if _, _, err := service.SubmitTaskForReview(context.Background(), request); err == nil {
		t.Fatal("short commit SHA was accepted")
	}
	if den.requestCalls != 0 {
		t.Fatalf("invalid request reached Den request_review: %d", den.requestCalls)
	}
}

func TestGateTimeoutRetryRetiresClosedOrDecidedReview(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  string
		round   int64
		verdict string
	}{
		{"human completion", "done", 7, ""},
		{"cancelled", "cancelled", 7, ""},
		{"approved but reopened", "review", 7, "looks_good"},
		{"changes requested", "in_progress", 7, "changes_requested"},
		{"superseded", "review", 8, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			den := &submissionDen{watchErr: errors.New("response lost after gate registration")}
			service, store, _ := submissionFixture(t, den)
			request := submissionRequestForTest()
			first, _, err := service.SubmitTaskForReview(ctx, request)
			if err != nil || first.Phase != SubmissionUnavailable || den.watchCalls != 1 {
				t.Fatalf("first receipt=%+v err=%v watches=%d", first, err, den.watchCalls)
			}
			den.taskContext = &TaskContext{ProjectID: request.ProjectID, TaskID: request.TaskID, Status: test.status, CurrentReviewRoundID: test.round, CurrentReviewVerdict: test.verdict}
			if _, err := service.AdvanceSubmissions(ctx); err != nil {
				t.Fatal(err)
			}
			record, err := store.GetSubmission(ctx, first.SubmissionID)
			if err != nil || record.Phase != SubmissionStale || record.JobID != "" {
				t.Fatalf("reconciled record=%+v err=%v", record, err)
			}
			if examined, err := service.AdvanceSubmissions(ctx); err != nil || examined {
				t.Fatalf("terminal submission was retried: examined=%v err=%v", examined, err)
			}
			if _, _, err := service.SubmitTaskForReview(ctx, request); err != nil {
				t.Fatal(err)
			}
			if den.watchCalls != 1 || den.readCalls != 0 || den.contextCalls != 0 || den.requestCalls != 1 {
				t.Fatalf("closed review caused external work: %+v", den)
			}
		})
	}
}

func TestGateRetryWaitsForAuthoritativeTaskRead(t *testing.T) {
	ctx := context.Background()
	den := &submissionDen{watchErr: errors.New("response lost")}
	service, store, _ := submissionFixture(t, den)
	first, _, err := service.SubmitTaskForReview(ctx, submissionRequestForTest())
	if err != nil {
		t.Fatal(err)
	}
	den.taskErr = errors.New("Den task read unavailable")
	if _, err := service.AdvanceSubmissions(ctx); err != nil {
		t.Fatal(err)
	}
	record, err := store.GetSubmission(ctx, first.SubmissionID)
	if err != nil || record.Phase != SubmissionUnavailable || den.watchCalls != 1 {
		t.Fatalf("unavailable task read advanced gate: record=%+v err=%v watches=%d", record, err, den.watchCalls)
	}
}

func TestAdvanceSubmissionsRecoversSubmissionPendingPastADay(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)}
	store, err := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "review.db"), clock, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	den := &submissionDen{
		watchGate: GateEvidence{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "pending", Handle: "41"},
	}
	service, err := New(store, den, &fakeRuntime{}, "review profile", WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	first, _, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || first.Phase != SubmissionGatePending {
		t.Fatalf("first receipt=%+v err=%v", first, err)
	}

	den.mu.Lock()
	den.readErr = errors.New("Den is down")
	den.mu.Unlock()
	if _, err := service.AdvanceSubmissions(context.Background()); err != nil {
		t.Fatal(err)
	}
	clock.now = clock.now.Add(25 * time.Hour)

	den.mu.Lock()
	den.readErr = nil
	den.readGates = []GateEvidence{{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "passed", Handle: "41", TerminalReason: "checks_passed"}}
	den.mu.Unlock()
	if examined, err := service.AdvanceSubmissions(context.Background()); err != nil || !examined {
		t.Fatalf("advance after a day examined=%v err=%v", examined, err)
	}
	record, err := store.GetSubmission(context.Background(), first.SubmissionID)
	if err != nil || record.Phase != SubmissionJobAdmitted || record.JobID == "" {
		t.Fatalf("submission after a day=%+v err=%v", record, err)
	}
}

func TestResubmissionAfterChangesRequestedStartsFreshReview(t *testing.T) {
	for _, test := range []struct {
		name    string
		summary string
	}{
		// The manual-review button replays the stored request unchanged.
		{name: "identical request", summary: ""},
		{name: "corrected summary", summary: "Finding answered on the thread; no code change."},
	} {
		t.Run(test.name, func(t *testing.T) {
			den := &submissionDen{watchGate: GateEvidence{Status: "passed", Handle: "43", TerminalReason: "checks_passed"}}
			store, err := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "review.db"), nil, 2)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			runtime := &fakeRuntime{completion: Completion{Verdict: "changes_requested", NewFindings: []NewFinding{{Category: "acceptance_gap", Summary: "needs another look"}}}}
			service, err := New(store, den, runtime, "review profile")
			if err != nil {
				t.Fatal(err)
			}
			request := submissionRequestForTest()
			first, _, err := service.SubmitTaskForReview(context.Background(), request)
			if err != nil || first.Phase != SubmissionJobAdmitted {
				t.Fatalf("first receipt=%+v err=%v", first, err)
			}

			// While the first job has no verdict yet, a repeat is a replay.
			replay, replayed, err := service.SubmitTaskForReview(context.Background(), request)
			if err != nil || !replayed || replay.SubmissionID != first.SubmissionID || replay.JobID != first.JobID {
				t.Fatalf("in-flight replay=%+v replayed=%v err=%v", replay, replayed, err)
			}

			if ran, err := service.RunOne(context.Background()); err != nil || !ran {
				t.Fatalf("run reviewer ran=%v err=%v", ran, err)
			}
			if job, err := store.Get(context.Background(), first.JobID); err != nil || job.State != Succeeded || job.Receipt == nil || job.Receipt.Verdict != "changes_requested" {
				t.Fatalf("first job=%+v err=%v", job, err)
			}

			den.mu.Lock()
			den.roundID = 8
			den.mu.Unlock()
			if test.summary != "" {
				request.ReviewSummary = test.summary
			}
			second, replayed, err := service.SubmitTaskForReview(context.Background(), request)
			if err != nil || replayed || second.SubmissionID == first.SubmissionID || second.Phase != SubmissionJobAdmitted ||
				second.ReviewRoundID != 8 || second.JobID == "" || second.JobID == first.JobID {
				t.Fatalf("re-review receipt=%+v replayed=%v err=%v", second, replayed, err)
			}
			if den.requestCalls != 2 {
				t.Fatalf("Den request_review calls=%d, want a second round", den.requestCalls)
			}
			retired, err := store.GetSubmission(context.Background(), first.SubmissionID)
			if err != nil || retired.Phase != SubmissionJobAdmitted || retired.JobID != first.JobID || !strings.Contains(retired.IdempotencyKey, ":retired:") {
				t.Fatalf("retired submission=%+v err=%v", retired, err)
			}
		})
	}
}

func TestResubmissionAfterLooksGoodStillReplays(t *testing.T) {
	den := &submissionDen{watchGate: GateEvidence{Status: "passed", Handle: "43", TerminalReason: "checks_passed"}}
	store, err := OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "review.db"), nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err := New(store, den, &fakeRuntime{completion: Completion{Verdict: "looks_good"}}, "review profile")
	if err != nil {
		t.Fatal(err)
	}
	first, _, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil {
		t.Fatal(err)
	}
	if ran, err := service.RunOne(context.Background()); err != nil || !ran {
		t.Fatalf("run reviewer ran=%v err=%v", ran, err)
	}
	again, replayed, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil || !replayed || again.SubmissionID != first.SubmissionID || again.JobID != first.JobID || den.requestCalls != 1 {
		t.Fatalf("looks_good resubmission=%+v replayed=%v requests=%d err=%v", again, replayed, den.requestCalls, err)
	}
}

func TestSnapshotListsSubmissionsWaitingOnTheirGate(t *testing.T) {
	den := &submissionDen{watchGate: GateEvidence{Repository: "owner/repo", Ref: "main", CommitSHA: submissionTestSHA, Status: "pending", Handle: "41"}}
	service, store, _ := submissionFixture(t, den)
	defer store.Close()
	receipt, _, err := service.SubmitTaskForReview(context.Background(), submissionRequestForTest())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := service.Snapshot(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Waiting) != 1 || snapshot.Queued != 0 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	waiting := snapshot.Waiting[0]
	if waiting.ID != receipt.SubmissionID || waiting.ProjectID != "dsh-crew" || waiting.TaskID != 7416 || waiting.ReviewRoundID != 7 || waiting.Phase != SubmissionGatePending {
		t.Fatalf("waiting=%+v", waiting)
	}
}

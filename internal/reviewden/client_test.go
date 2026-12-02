package reviewden

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"crew-services/internal/review"
)

const reviewDenTestSHA = "0123456789abcdef0123456789abcdef01234567"

func TestGetReviewContextMapsTypedStructuredContent(t *testing.T) {
	workspace := testCheckout(t, filepath.Join(t.TempDir(), "repo"), "https://github.com/owner/repo.git")
	var gotRequests []struct {
		Method string `json:"method"`
		Params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"params"`
	}
	reviewStructured := map[string]any{
		"schema": "den_review.reviewer_context.v1", "schema_version": 1,
		"project_id": "dsh-crew", "task_id": 7416,
		"task":            map[string]any{"id": 7416, "project_id": "dsh-crew", "root_path": workspace},
		"current_round":   map[string]any{"id": 12, "project_id": "dsh-crew", "task_id": 7416},
		"next_state":      "source_review_ready",
		"prior_findings":  []map[string]any{{"id": "R7416-1", "summary": "recheck claim expiry"}},
		"rereview_packet": map[string]any{"round": 12, "addresses": []string{"R7416-1"}},
	}
	taskStructured := map[string]any{
		"schema_version": "1", "project_id": "dsh-crew", "task_id": 7416,
		"task":            map[string]any{"id": 7416, "project_id": "dsh-crew", "title": "Review task", "description": "canonical task description", "status": "review"},
		"recent_messages": []map[string]any{{"id": 71, "sender": "implementer", "content": "The implementation is ready for review."}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Fatalf("authorization = %q", got)
		}
		var gotRequest struct {
			Method string `json:"method"`
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&gotRequest); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		gotRequests = append(gotRequests, gotRequest)
		switch gotRequest.Params.Name {
		case "get_review_context":
			writeToolResult(w, reviewStructured)
		case "get_task_context":
			writeToolResult(w, taskStructured)
		default:
			t.Fatalf("unexpected Den tool %q", gotRequest.Params.Name)
		}
	}))
	defer server.Close()
	client, err := New(server.URL, "secret", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	key := review.Key{ProjectID: "dsh-crew", TaskID: 7416, ReviewRoundID: 12, CorrelationID: "corr"}
	got, err := client.GetReviewContext(context.Background(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != key || got.NextState != "source_review_ready" || got.Workspace != workspace {
		t.Fatalf("context = %+v", got)
	}
	var material map[string]any
	if err := json.Unmarshal(got.Material, &material); err != nil {
		t.Fatalf("material is not JSON: %v", err)
	}
	materialTask, ok := material["task"].(map[string]any)
	if !ok || materialTask["description"] != "canonical task description" || materialTask["root_path"] != workspace {
		t.Fatalf("merged task material = %#v", material["task"])
	}
	if _, ok := material["recent_messages"]; !ok {
		t.Fatalf("merged material omitted recent_messages: %s", got.Material)
	}
	if len(gotRequests) != 2 || gotRequests[0].Method != "tools/call" || gotRequests[0].Params.Name != "get_review_context" || gotRequests[1].Params.Name != "get_task_context" {
		t.Fatalf("requests = %+v", gotRequests)
	}
	var args map[string]any
	if err := json.Unmarshal(gotRequests[0].Params.Arguments, &args); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(args, map[string]any{"task_id": float64(7416)}) {
		t.Fatalf("arguments = %#v", args)
	}
}

func TestGetReviewContextTypedNoCurrentRoundIsStale(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeToolResult(w, map[string]any{
			"schema": "den_review.reviewer_context.v1", "schema_version": 1,
			"task_id": 7416, "error_code": "review_context_unavailable", "reason": "no_current_round", "retryable": false,
		})
	}))
	defer server.Close()
	client, err := New(server.URL, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetReviewContext(context.Background(), review.Key{ProjectID: "dsh-crew", TaskID: 7416, ReviewRoundID: 12, CorrelationID: "corr"}, "")
	if !errors.Is(err, review.ErrStaleRound) {
		t.Fatalf("error = %v, want stale round", err)
	}
}

func TestGetReviewContextRequiresAbsoluteRootPathNotRepositoryHandle(t *testing.T) {
	for name, rootPath := range map[string]string{
		"missing":    "",
		"whitespace": " \t ",
		"relative":   "checkout",
	} {
		t.Run(name, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var request struct {
					Params struct {
						Name string `json:"name"`
					} `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				if request.Params.Name != "get_review_context" {
					t.Fatalf("unexpected Den request %q", request.Params.Name)
				}
				writeToolResult(w, map[string]any{
					"project_id": "dsh-crew", "task_id": 7416,
					"task":          map[string]any{"id": 7416, "project_id": "dsh-crew", "root_path": rootPath, "repository_handle": "owner/repo"},
					"current_round": map[string]any{"id": 12, "project_id": "dsh-crew", "task_id": 7416},
				})
			}))
			defer server.Close()
			client, err := New(server.URL, "", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.GetReviewContext(context.Background(), review.Key{ProjectID: "dsh-crew", TaskID: 7416, ReviewRoundID: 12, CorrelationID: "corr"}, "")
			if !errors.Is(err, review.ErrWorkspaceRequired) || !strings.Contains(err.Error(), "set Den project root_path") {
				t.Fatalf("error = %v", err)
			}
			if calls != 1 {
				t.Fatalf("Den calls = %d, want only get_review_context", calls)
			}
		})
	}
}

func TestRequestReviewAndGitHubGateMethodsMapDenAuthority(t *testing.T) {
	var calls []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		var arguments map[string]any
		if err := json.Unmarshal(request.Params.Arguments, &arguments); err != nil {
			t.Fatalf("decode arguments: %v", err)
		}
		calls = append(calls, map[string]any{"name": request.Params.Name, "arguments": arguments})
		switch request.Params.Name {
		case "request_review":
			writeToolResult(w, map[string]any{"id": 12, "project_id": "dsh-crew", "task_id": 7416, "review_round_id": 12})
		case "watch_github_checks":
			writeToolResult(w, map[string]any{
				"id": 44, "project_id": "dsh-crew", "task_id": 7416, "repository": "owner/repo",
				"commit_sha": reviewDenTestSHA, "ref": "main", "status": "pending",
				"observed_check_runs": nil,
			})
		case "get_github_check_gate":
			writeToolResult(w, map[string]any{
				"id": 44, "project_id": "dsh-crew", "task_id": 7416, "repository": "owner/repo",
				"commit_sha": reviewDenTestSHA, "ref": "main", "status": "failed",
				"terminal_reason": "required_checks_missing", "failure_summary": "lint was not observed", "attempt": 2,
				"check_runs": []map[string]any{
					{"name": "test", "status": "completed", "conclusion": "failure", "details_url": "https://github.com/owner/repo/actions/runs/1/job/2"},
					{"name": "build", "status": "completed", "conclusion": "success", "details_url": "https://github.com/owner/repo/actions/runs/1/job/3"},
					{"name": "slow", "status": "in_progress", "details_url": "https://github.com/owner/repo/actions/runs/1/job/4"},
				},
				"missing_required_checks": []string{"lint"},
			})
		default:
			t.Fatalf("unexpected Den tool %q", request.Params.Name)
		}
	}))
	defer server.Close()
	client, err := New(server.URL, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	request := review.SubmissionRequest{
		ProjectID: "dsh-crew", TaskID: 7416, Repository: "owner/repo", CommitSHA: reviewDenTestSHA,
		Ref: "main", RequiredChecks: []string{"lint"}, ReviewSummary: "Please review this exact commit.", Reviewer: "@reviewer",
		BaseCommit: strings.Repeat("b", 40), SupersedesRound: func() *int64 { id := int64(11); return &id }(), SupersedeReason: "Corrected range",
	}
	round, err := client.RequestReview(context.Background(), request)
	if err != nil || round.ID != 12 || round.ProjectID != request.ProjectID || round.TaskID != request.TaskID {
		t.Fatalf("round=%+v err=%v", round, err)
	}
	gateRequest := review.GateRequest{ProjectID: request.ProjectID, TaskID: request.TaskID, Repository: request.Repository, CommitSHA: request.CommitSHA, Ref: request.Ref, RequiredChecks: request.RequiredChecks, RequestedBy: request.Reviewer}
	pending, err := client.WatchGitHubChecks(context.Background(), gateRequest)
	if err != nil || pending.Handle != "44" || pending.Status != "pending" || pending.CommitSHA != request.CommitSHA {
		t.Fatalf("pending gate=%+v err=%v", pending, err)
	}
	failed, err := client.GetGitHubCheckGate(context.Background(), gateRequest)
	if err != nil || failed.Status != "failed" || failed.TerminalReason != "required_checks_missing" || failed.FailureSummary != "lint was not observed" {
		t.Fatalf("failed gate=%+v err=%v", failed, err)
	}
	wantChecks := []review.GateCheck{{Name: "test", Conclusion: "failure", URL: "https://github.com/owner/repo/actions/runs/1/job/2"}, {Name: "lint", Conclusion: "missing"}}
	if failed.Attempt != 2 || len(failed.FailedChecks) != len(wantChecks) || failed.FailedChecks[0] != wantChecks[0] || failed.FailedChecks[1] != wantChecks[1] {
		t.Fatalf("failed gate checks=%+v attempt=%d", failed.FailedChecks, failed.Attempt)
	}
	// Den sends observed_check_runs null when GitHub had none; a response
	// without the field says nothing about it.
	if !pending.NoCheckRuns || failed.NoCheckRuns {
		t.Fatalf("no check runs: pending=%v failed=%v", pending.NoCheckRuns, failed.NoCheckRuns)
	}
	if len(pending.FailedChecks) != 0 {
		t.Fatalf("pending gate reported failed checks %+v", pending.FailedChecks)
	}
	if len(calls) != 3 || calls[0]["name"] != "request_review" || calls[1]["name"] != "watch_github_checks" || calls[2]["name"] != "get_github_check_gate" {
		t.Fatalf("calls=%v", calls)
	}
	requestArgs := calls[0]["arguments"].(map[string]any)
	source, ok := requestArgs["source"].(map[string]any)
	if !ok || source["repository"] != request.Repository || source["commit_sha"] != request.CommitSHA || source["base_commit"] != request.BaseCommit || requestArgs["supersedes_round"] != float64(11) || requestArgs["supersede_reason"] != "Corrected range" {
		t.Fatalf("source or supersession fields lost: %#v", requestArgs)
	}
	if requestArgs["task_id"] != float64(7416) || requestArgs["requested_by"] != "@reviewer" || !strings.Contains(requestArgs["notes"].(string), reviewDenTestSHA) {
		t.Fatalf("request args=%#v", requestArgs)
	}
	if _, present := requestArgs["project_id"]; present {
		t.Fatal("task-scoped request_review must not send project_id")
	}
	if watchArgs := calls[1]["arguments"].(map[string]any); watchArgs["timeout_seconds"] != float64(6*60*60) {
		t.Fatalf("gate registration must request the 6h default timeout: %#v", watchArgs)
	}
	if readArgs := calls[2]["arguments"].(map[string]any); readArgs["timeout_seconds"] != nil {
		t.Fatalf("reading a gate must not send a timeout: %#v", readArgs)
	}
}

func TestGateTimeoutIsConfigurableWithinDenLimit(t *testing.T) {
	var timeouts []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct {
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		timeouts = append(timeouts, request.Params.Arguments["timeout_seconds"])
		writeToolResult(w, map[string]any{"id": 44, "task_id": 7416, "repository": "owner/repo", "commit_sha": reviewDenTestSHA, "status": "pending"})
	}))
	defer server.Close()
	client, err := New(server.URL, "", server.Client(), WithGateTimeout(9*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.WatchGitHubChecks(context.Background(), review.GateRequest{ProjectID: "dsh-crew", TaskID: 7416, Repository: "owner/repo", CommitSHA: reviewDenTestSHA, Ref: "main", RequiredChecks: []string{"verify"}, RequestedBy: "@reviewer"}); err != nil {
		t.Fatal(err)
	}
	if len(timeouts) != 1 || timeouts[0] != float64(9*60*60) {
		t.Fatalf("timeout_seconds sent = %v", timeouts)
	}
	for _, invalid := range []time.Duration{0, -time.Minute, 12*time.Hour + time.Second, 90 * time.Millisecond} {
		if _, err := New(server.URL, "", nil, WithGateTimeout(invalid)); err == nil {
			t.Fatalf("gate timeout %s was accepted", invalid)
		}
	}
}

func TestManualReviewMethodsUseCanonicalTaskAndNoInventedSourceSHA(t *testing.T) {
	var calls []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		var arguments map[string]any
		if err := json.Unmarshal(request.Params.Arguments, &arguments); err != nil {
			t.Fatalf("decode arguments: %v", err)
		}
		calls = append(calls, map[string]any{"name": request.Params.Name, "arguments": arguments})
		switch request.Params.Name {
		case "get_task_context":
			writeToolResult(w, map[string]any{
				"schema_version": "1", "project_id": "dsh-crew", "task_id": 7416,
				"task":            map[string]any{"id": 7416, "project_id": "dsh-crew", "status": "review", "title": "Manual review", "description": "review this"},
				"recent_messages": []map[string]any{{"id": 5, "content": "ready"}},
				"workflow":        map[string]any{"current_review_round": map[string]any{"id": 19}, "current_verdict": "looks_good"},
			})
		case "request_review":
			writeToolResult(w, map[string]any{"id": 19, "project_id": "dsh-crew", "task_id": 7416, "review_round_id": 19})
		default:
			t.Fatalf("unexpected Den operation %q", request.Params.Name)
		}
	}))
	defer server.Close()
	client, err := New(server.URL, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	task, err := client.GetTaskContext(context.Background(), review.TaskKey{ProjectID: "dsh-crew", TaskID: 7416})
	if err != nil || task.Status != "review" || task.CurrentReviewRoundID != 19 || task.CurrentReviewVerdict != "looks_good" || task.Title != "Manual review" {
		t.Fatalf("task=%+v err=%v", task, err)
	}
	request := review.ManualReviewRequest{ProjectID: "dsh-crew", TaskID: 7416, Ref: "main", Reviewer: "@reviewer", Preamble: "review current code on main"}
	round, err := client.RequestManualReview(context.Background(), request)
	if err != nil || round.ID != 19 || round.ProjectID != request.ProjectID || round.TaskID != request.TaskID {
		t.Fatalf("round=%+v err=%v", round, err)
	}
	if len(calls) != 2 || calls[0]["name"] != "get_task_context" || calls[1]["name"] != "request_review" {
		t.Fatalf("calls=%v", calls)
	}
	arguments := calls[1]["arguments"].(map[string]any)
	if arguments["task_id"] != float64(7416) || arguments["branch"] != "main" || arguments["base_branch"] != "main" || arguments["notes"] != request.Preamble {
		t.Fatalf("manual request arguments=%#v", arguments)
	}
	for _, sourceField := range []string{"repository", "commit_sha", "ref"} {
		if _, present := arguments[sourceField]; present {
			t.Fatalf("manual request fabricated source field %q: %#v", sourceField, arguments)
		}
	}
}

func TestFinalizeReviewMapsReceiptAndArguments(t *testing.T) {
	var gotArgs map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if request.Params.Name != "finalize_review" {
			t.Fatalf("tool = %q", request.Params.Name)
		}
		if err := json.Unmarshal(request.Params.Arguments, &gotArgs); err != nil {
			t.Fatalf("decode arguments: %v", err)
		}
		writeToolResult(w, map[string]any{
			"schema": "den_review.completion_receipt.v1", "schema_version": 1,
			"id": 99, "project_id": "dsh-crew", "task_id": 7416, "review_round_id": 12,
			"verdict": "changes_requested", "target_task_status": "in_progress", "state": "complete",
			"packet_id": 1001, "packet_message_id": 1002, "message_id": 1003,
			"resulting_task_status": "in_progress",
		})
	}))
	defer server.Close()
	client, err := New(server.URL, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	key := review.Key{ProjectID: "dsh-crew", TaskID: 7416, ReviewRoundID: 12, CorrelationID: "corr"}
	receipt, err := client.FinalizeReview(context.Background(), review.Finalization{
		Key: key, Reviewer: "reviewer-codex",
		Completion: review.Completion{
			Verdict: "changes_requested", Notes: "please fix this", Evidence: "go test ./... passed",
			PriorResolutions: []review.FindingResolution{{FindingID: 7, Status: "verified_fixed", VerificationNote: "tested"}},
			NewFindings:      []review.NewFinding{{Category: "blocking_bug", Summary: "broken", Notes: "details", FileReferences: []string{"x.go:1"}, TestCommands: []string{"go test ./..."}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.FinalizationID != 99 || receipt.PacketID != 1001 || receipt.ResultingTaskStatus != "in_progress" || receipt.Verdict != "changes_requested" {
		t.Fatalf("receipt = %+v", receipt)
	}
	if gotArgs["review_round_id"] != float64(12) || gotArgs["decided_by"] != "reviewer-codex" || gotArgs["notes"] != "please fix this\n\nEvidence:\ngo test ./... passed" {
		t.Fatalf("arguments = %#v", gotArgs)
	}
	if _, ok := gotArgs["project_id"]; ok {
		t.Fatal("project_id must not be sent to finalize_review")
	}
}

func TestFinalizeReviewClassifiesStaleAndConflict(t *testing.T) {
	for name, outcome := range map[string]struct {
		message string
		want    error
	}{
		"stale": {
			message: `{"error":"den_backend_request_failed","message":"{\"error\":{\"code\":\"stale_review_round\",\"message\":\"round is no longer current\"}}"}`,
			want:    review.ErrStaleRound,
		},
		"conflict": {
			message: `{"error":"den_backend_request_failed","message":"{\"error\":{\"code\":\"review_finalization_conflict\",\"message\":\"different decision identity\"}}"}`,
			want:    review.ErrDenConflict,
		},
		"rejected": {
			message: `{"error":"den_backend_request_failed","message":"{\"error\":{\"code\":\"review_request_too_large\",\"message\":\"review request exceeds the bounded payload budget\"}}"}`,
			want:    review.ErrDenRejected,
		},
		"task not reviewable": {
			message: `{"error":"den_backend_request_failed","message":"{\"error\":{\"code\":\"task_not_reviewable\",\"message\":\"task is not reviewable for packet kind: done\"}}"}`,
			want:    review.ErrTaskNotReviewable,
		},
		"task not reviewable in text": {
			message: `{"error":"den_backend_request_failed","message":"task_not_reviewable: task is not reviewable for packet kind: cancelled"}`,
			want:    review.ErrTaskNotReviewable,
		},
		"unresolved findings": {
			message: `{"error":"den_backend_request_failed","message":"{\"error\":{\"code\":\"unresolved_review_findings\",\"message\":\"looks_good requires no unresolved findings for the task\"}}"}`,
			want:    review.ErrDenRejected,
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeErrorToolResult(w, outcome.message)
			}))
			client, err := New(server.URL, "", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.FinalizeReview(context.Background(), review.Finalization{
				Key: review.Key{ProjectID: "dsh-crew", TaskID: 7416, ReviewRoundID: 12, CorrelationID: "corr"}, Reviewer: "reviewer",
				Completion: review.Completion{Verdict: "looks_good"},
			})
			server.Close()
			if !errors.Is(err, outcome.want) {
				t.Fatalf("error = %v, want %v", err, outcome.want)
			}
		})
	}
}

func TestValidateFinalizationUsesEncodedDenRequestSize(t *testing.T) {
	client, err := New("http://den.test/mcp", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	finalization := review.Finalization{
		Key:        review.Key{ProjectID: "dsh-crew", TaskID: 7416, ReviewRoundID: 12, CorrelationID: "corr"},
		Reviewer:   "reviewer",
		Completion: review.Completion{Verdict: "looks_good", Notes: strings.Repeat(">", 2800)},
	}
	if err := client.ValidateFinalization(finalization); !errors.Is(err, review.ErrDenRejected) {
		t.Fatalf("encoded oversize validation error = %v", err)
	}
	finalization.Completion.Notes = "concise"
	if err := client.ValidateFinalization(finalization); err != nil {
		t.Fatalf("concise finalization rejected: %v", err)
	}
	finalization.Completion.NewFindings = []review.NewFinding{{Category: "follow_up_candidate", Summary: "non-blocking note"}}
	if err := client.ValidateFinalization(finalization); !errors.Is(err, review.ErrDenRejected) {
		t.Fatalf("looks_good with new finding validation error = %v", err)
	}
}

func TestNewRejectsInvalidEndpoint(t *testing.T) {
	for _, endpoint := range []string{"", "localhost:5199/mcp", "ftp://den/mcp", "http://den/mcp#fragment"} {
		if _, err := New(endpoint, "", nil); err == nil {
			t.Fatalf("New(%q) succeeded", endpoint)
		}
	}
}

func writeToolResult(w http.ResponseWriter, structured any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": "1",
		"result": map[string]any{
			"content": []map[string]string{{"type": "text", "text": "ok"}},
			"isError": false, "structuredContent": structured,
		},
	})
}

func writeErrorToolResult(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": "1",
		"result": map[string]any{
			"content": []map[string]string{{"type": "text", "text": message}},
			"isError": true, "structuredContent": json.RawMessage(message),
		},
	})
}

func TestReviewContextDiscoversProjectCheckoutAndPreservesMetadata(t *testing.T) {
	root := t.TempDir()
	workspace := testCheckout(t, filepath.Join(root, "renamed"), "git@github.com:owner/project.git")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		switch request.Params.Name {
		case "get_project":
			writeToolResult(w, map[string]any{"project": map[string]any{"id": "project", "repository_url": "https://github.com/owner/project"}})
		case "get_review_context":
			writeToolResult(w, map[string]any{"project_id": "project", "task_id": 1, "task": map[string]any{"id": 1, "project_id": "project", "root_path": "", "repository_url": "https://github.com/owner/project"}, "current_round": map[string]any{"id": 2, "project_id": "project", "task_id": 1}, "next_state": "source_review_ready"})
		case "get_task_context":
			writeToolResult(w, map[string]any{"project_id": "project", "task_id": 1, "task": map[string]any{"id": 1, "project_id": "project", "status": "review", "description": "Review this code."}})
		default:
			t.Fatalf("unexpected tool %s", request.Params.Name)
		}
	}))
	defer server.Close()
	client, err := New(server.URL, "", server.Client(), WithWorkspaceRoots([]string{root}))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.ValidateWorkspace(context.Background(), review.TaskKey{ProjectID: "project", TaskID: 1}); err != nil {
		t.Fatal(err)
	}
	got, err := client.GetReviewContext(context.Background(), review.Key{ProjectID: "project", TaskID: 1, ReviewRoundID: 2, CorrelationID: "corr"}, "")
	if err != nil || got.Workspace != workspace {
		t.Fatalf("context=%+v err=%v", got, err)
	}
	var material struct {
		Task struct {
			RootPath          string `json:"root_path"`
			ResolvedWorkspace string `json:"resolved_workspace"`
			RepositoryURL     string `json:"repository_url"`
		} `json:"task"`
	}
	if err := json.Unmarshal(got.Material, &material); err != nil {
		t.Fatal(err)
	}
	if material.Task.RootPath != "" || material.Task.ResolvedWorkspace != workspace || material.Task.RepositoryURL != "https://github.com/owner/project" {
		t.Fatalf("material=%s", got.Material)
	}
}

func TestTaskContextRejectsUnavailableLifecycleAuthority(t *testing.T) {
	for _, source := range []string{"task", "workflow"} {
		t.Run(source, func(t *testing.T) {
			data := []byte(`{"project_id":"project","task_id":1,"task":{"id":1,"project_id":"project","status":"review"},"source_status":[{"source":"` + source + `","state":"unavailable"}]}`)
			_, _, _, err := decodeTaskContext(data, review.TaskKey{ProjectID: "project", TaskID: 1})
			if err == nil {
				t.Fatal("degraded lifecycle read was accepted as authoritative")
			}
		})
	}
}

func TestDoneNotifyTargetsReadsTheProjectSetting(t *testing.T) {
	projects := map[string]any{
		"with":    map[string]any{"project": map[string]any{"id": "with", "crew_notify": map[string]any{"on_done": []map[string]any{{"address": "with.lead", "policy": "no_wake"}, {"address": "with.deploy", "policy": "next_turn"}}}}},
		"without": map[string]any{"project": map[string]any{"id": "without"}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					ProjectID string `json:"project_id"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Params.Name != "get_project" {
			t.Fatalf("request = %+v, %v", request, err)
		}
		writeToolResult(w, projects[request.Params.Arguments.ProjectID])
	}))
	defer server.Close()
	client, err := New(server.URL, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.DoneNotifyTargets(context.Background(), "with")
	if err != nil || len(got) != 2 || got[0] != (review.CrewNotifyTarget{Address: "with.lead", Policy: "no_wake"}) || got[1].Policy != "next_turn" {
		t.Fatalf("with = %+v, %v", got, err)
	}
	if got, err := client.DoneNotifyTargets(context.Background(), "without"); err != nil || got != nil {
		t.Fatalf("without = %+v, %v", got, err)
	}
}

// A project whose work spans repositories, with a stale root_path and no
// repository URL: the submission's repository picks the checkout.
func TestReviewContextUsesTheSubmittedRepositorysCheckout(t *testing.T) {
	root := t.TempDir()
	tales := testCheckout(t, filepath.Join(root, "tales"), "git@github.com:owner/tales.git")
	covers := testCheckout(t, filepath.Join(root, "covers"), "git@github.com:owner/covers.git")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		switch request.Params.Name {
		case "get_review_context":
			writeToolResult(w, map[string]any{"project_id": "project", "task_id": 1, "task": map[string]any{"id": 1, "project_id": "project", "root_path": "/tmp/long-gone-review-checkout"}, "current_round": map[string]any{"id": 2, "project_id": "project", "task_id": 1}, "next_state": "source_review_ready"})
		case "get_task_context":
			writeToolResult(w, map[string]any{"project_id": "project", "task_id": 1, "task": map[string]any{"id": 1, "project_id": "project", "status": "review", "description": "Review this code."}})
		default:
			t.Fatalf("unexpected tool %s", request.Params.Name)
		}
	}))
	defer server.Close()
	client, err := New(server.URL, "", server.Client(), WithWorkspaceRoots([]string{root}))
	if err != nil {
		t.Fatal(err)
	}
	key := review.Key{ProjectID: "project", TaskID: 1, ReviewRoundID: 2, CorrelationID: "corr"}
	for repository, want := range map[string]string{"owner/tales": tales, "owner/covers": covers} {
		got, err := client.GetReviewContext(context.Background(), key, repository)
		if err != nil || got.Workspace != want {
			t.Fatalf("%s: context=%+v err=%v", repository, got, err)
		}
	}
	// Without a repository it still needs the project's own settings.
	if _, err := client.GetReviewContext(context.Background(), key, ""); !errors.Is(err, review.ErrWorkspaceRequired) {
		t.Fatalf("no repository and a stale root_path: err=%v", err)
	}
}

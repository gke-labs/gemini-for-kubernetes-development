// Copyright 2026 The Gemini For Kubernetes Development Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gh "github.com/google/go-github/v68/github"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs"
)

func testRepo() domain.RepoRef {
	return domain.RepoRef{Host: "github.com", Owner: "acme", Name: "widgets"}
}

func newTestProvider(t *testing.T, handler http.Handler, opts ...func(*Options)) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	o := Options{
		TokenSource:     vcs.StaticTokenSource{Value: "test-token"},
		BotLogin:        "overseer-bot",
		BaseURL:         srv.URL,
		TrustedUsers:    []string{"trusted-alice"},
		AllowlistedBots: []string{"dependabot[bot]"},
	}
	for _, fn := range opts {
		fn(&o)
	}
	p, err := New(o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p, srv
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestListIssuesSkipsPRsAndORLabels(t *testing.T) {
	var seenLabels []string
	var seenAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/issues", func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		lbl := r.URL.Query().Get("labels")
		seenLabels = append(seenLabels, lbl)
		switch lbl {
		case "overseer":
			writeJSON(w, 200, []map[string]any{
				{"number": 1, "title": "real issue 1", "state": "open", "user": map[string]any{"login": "owner1"}, "author_association": "OWNER"},
				{"number": 2, "title": "shared issue 2", "state": "open", "user": map[string]any{"login": "ext"}},
				{"number": 3, "title": "actually a PR", "state": "open", "pull_request": map[string]any{"url": "https://example.com/pr/3"}},
			})
		case "overseer/plan":
			writeJSON(w, 200, []map[string]any{
				{"number": 2, "title": "shared issue 2", "state": "open", "user": map[string]any{"login": "ext"}},
				{"number": 4, "title": "plan issue 4", "state": "open", "user": map[string]any{"login": "trusted-alice"}},
			})
		default:
			t.Errorf("unexpected labels query: %q", lbl)
			writeJSON(w, 200, []any{})
		}
	})

	p, _ := newTestProvider(t, mux)
	issues, err := p.ListIssues(context.Background(), testRepo(), vcs.ListFilter{
		Labels: []string{"overseer", "overseer/plan"},
	})
	if err != nil {
		t.Fatalf("ListIssues: %v", err)
	}
	if seenAuth != "Bearer test-token" {
		t.Fatalf("unexpected Authorization header: %q", seenAuth)
	}
	if len(issues) != 3 {
		t.Fatalf("expected 3 deduplicated issues (excluding PR), got %d: %+v", len(issues), issues)
	}
	if issues[0].ID != "1" || issues[1].ID != "2" || issues[2].ID != "4" {
		t.Fatalf("unexpected issue IDs: %+v", issues)
	}
	if issues[0].AuthorTrust != domain.TrustOwner || issues[1].AuthorTrust != domain.TrustExternal || issues[2].AuthorTrust != domain.TrustMember {
		t.Fatalf("unexpected trust levels: %+v", issues)
	}
	if len(seenLabels) != 2 {
		t.Fatalf("expected 2 separate label queries for OR semantics, got %v", seenLabels)
	}
}

func TestETagCachingAndEviction(t *testing.T) {
	var hits atomic.Int32
	var sawIfNoneMatch atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/issues/42", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("If-None-Match") == `"etag-42"` {
			sawIfNoneMatch.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-42"`)
		writeJSON(w, 200, map[string]any{"number": 42, "title": "cached issue", "state": "open"})
	})

	p, _ := newTestProvider(t, mux)
	ctx := context.Background()

	iss1, err := p.GetIssue(ctx, testRepo(), "42")
	if err != nil || iss1.Title != "cached issue" {
		t.Fatalf("first GetIssue: %+v err=%v", iss1, err)
	}
	iss2, err := p.GetIssue(ctx, testRepo(), "42")
	if err != nil || iss2.Title != "cached issue" {
		t.Fatalf("second GetIssue (304 replay): %+v err=%v", iss2, err)
	}
	if hits.Load() != 2 || sawIfNoneMatch.Load() != 1 {
		t.Fatalf("expected 2 requests with 1 If-None-Match, got hits=%d inm=%d", hits.Load(), sawIfNoneMatch.Load())
	}

	// Verify bounded eviction directly on etagTransport.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := `"` + r.URL.Path + `"`
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", tag)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	defer srv.Close()

	rt := newETagTransport(http.DefaultTransport, 2)
	hc := &http.Client{Transport: rt}
	for _, path := range []string{"/a", "/b", "/c"} {
		resp, err := hc.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
	}
	if rt.get(srv.URL+"/a\x00") != nil {
		t.Fatal("expected /a to be evicted when maxEntries=2")
	}
	if rt.get(srv.URL+"/b\x00") == nil || rt.get(srv.URL+"/c\x00") == nil {
		t.Fatal("expected /b and /c to remain cached")
	}
}

func TestListCommentsAndReplyRouting(t *testing.T) {
	t0 := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	var inlineReplyTo int64
	var postedIssueComment bool

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/issues/7/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postedIssueComment = true
			writeJSON(w, 201, map[string]any{"id": 900, "body": "reply"})
			return
		}
		writeJSON(w, 200, []map[string]any{
			{"id": 100, "body": "issue comment", "created_at": t0.Add(2 * time.Minute), "user": map[string]any{"login": "alice"}, "author_association": "MEMBER"},
		})
	})
	mux.HandleFunc("/repos/acme/widgets/pulls/7/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var payload struct {
				Body      string `json:"body"`
				InReplyTo int64  `json:"in_reply_to"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			inlineReplyTo = payload.InReplyTo
			writeJSON(w, 201, map[string]any{"id": 201, "body": payload.Body, "in_reply_to_id": payload.InReplyTo})
			return
		}
		writeJSON(w, 200, []map[string]any{
			{"id": 200, "body": "inline comment", "path": "main.go", "line": 12, "created_at": t0, "user": map[string]any{"login": "bob"}, "author_association": "COLLABORATOR"},
		})
	})
	mux.HandleFunc("/repos/acme/widgets/pulls/comments/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/widgets/pulls/comments/200":
			writeJSON(w, 200, map[string]any{"id": 200, "body": "inline comment"})
		case "/repos/acme/widgets/pulls/comments/202":
			writeJSON(w, 200, map[string]any{"id": 202, "body": "nested reply", "in_reply_to_id": 200})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mux.HandleFunc("/repos/acme/widgets/pulls/7/reviews", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, []map[string]any{
			{"id": 300, "body": "   ", "submitted_at": t0.Add(30 * time.Second), "user": map[string]any{"login": "empty"}},
			{"id": 301, "body": "review summary", "submitted_at": t0.Add(time.Minute), "user": map[string]any{"login": "overseer-bot"}},
		})
	})

	p, _ := newTestProvider(t, mux)
	ctx := context.Background()

	comments, err := p.ListComments(ctx, testRepo(), "7")
	if err != nil {
		t.Fatalf("ListComments: %v", err)
	}
	if len(comments) != 3 {
		t.Fatalf("expected 3 non-empty comments, got %d: %+v", len(comments), comments)
	}
	if comments[0].ID != "rc:200" || comments[1].ID != "rv:301" || comments[2].ID != "ic:100" {
		t.Fatalf("unexpected merged order: %+v", comments)
	}
	if comments[0].Path != "main.go" || comments[0].Line != 12 || comments[0].ThreadID != "rc:200" {
		t.Fatalf("unexpected inline metadata: %+v", comments[0])
	}
	if !comments[1].IsBot || comments[1].Trust != domain.TrustBot {
		t.Fatalf("expected bot review summary: %+v", comments[1])
	}

	rid, err := p.ReplyToComment(ctx, testRepo(), "7", "rc:200", "fixed")
	if err != nil || rid != "rc:201" || inlineReplyTo != 200 {
		t.Fatalf("inline reply failed: id=%q in_reply_to=%d err=%v", rid, inlineReplyTo, err)
	}

	inlineReplyTo = 0
	rid, err = p.ReplyToComment(ctx, testRepo(), "7", "rc:202", "nested ack")
	if err != nil || rid != "rc:201" || inlineReplyTo != 200 {
		t.Fatalf("non-root inline reply should resolve to root 200: id=%q in_reply_to=%d err=%v", rid, inlineReplyTo, err)
	}

	cid, err := p.ReplyToComment(ctx, testRepo(), "7", "rv:301", "ack")
	if err != nil || cid != "ic:900" || !postedIssueComment {
		t.Fatalf("rv reply failed: id=%q posted=%v err=%v", cid, postedIssueComment, err)
	}
}

func TestGetChecksCombinesCheckRunsAndStatuses(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/commits/deadbeef/check-runs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"total_count": 3,
			"check_runs": []map[string]any{
				{"name": "unit", "status": "completed", "conclusion": "success"},
				{"name": "lint", "status": "in_progress"},
				{
					"name": "e2e", "status": "completed", "conclusion": "failure",
					"html_url": "https://ci.example/e2e",
					"output":   map[string]any{"title": "boom", "summary": strings.Repeat("a", 3000)},
				},
			},
		})
	})
	mux.HandleFunc("/repos/acme/widgets/commits/deadbeef/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"state": "failure",
			"statuses": []map[string]any{
				{"context": "legacy/ok", "state": "success"},
				{"context": "legacy/pending", "state": "pending"},
				{"context": "legacy/err", "state": "error", "description": "timed out", "target_url": "https://ci.example/legacy"},
			},
		})
	})

	p, _ := newTestProvider(t, mux)
	sum, err := p.GetChecks(context.Background(), testRepo(), "deadbeef")
	if err != nil {
		t.Fatalf("GetChecks: %v", err)
	}
	if sum.State != domain.CheckFailing {
		t.Fatalf("expected failing, got %s", sum.State)
	}
	if len(sum.Pending) != 2 || len(sum.Failed) != 2 {
		t.Fatalf("expected 2 pending & 2 failed, got %+v", sum)
	}
	if len(sum.Failed[0].Summary) > maxCheckFailureSnippet {
		t.Fatalf("failure snippet exceeded %d bytes: %d", maxCheckFailureSnippet, len(sum.Failed[0].Summary))
	}
}

func TestUpsertKeyedCommentCreateThenUpdate(t *testing.T) {
	var mu sync.Mutex
	var stored []map[string]any

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/issues/9/comments", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, 200, stored)
		case http.MethodPost:
			var payload map[string]string
			_ = json.NewDecoder(r.Body).Decode(&payload)
			c := map[string]any{"id": 500, "body": payload["body"], "user": map[string]any{"login": "overseer-bot"}}
			stored = append(stored, c)
			writeJSON(w, 201, c)
		}
	})
	mux.HandleFunc("/repos/acme/widgets/issues/comments/500", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("expected PATCH, got %s", r.Method)
		}
		var payload map[string]string
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		stored[0]["body"] = payload["body"]
		mu.Unlock()
		writeJSON(w, 200, map[string]any{"id": 500, "body": payload["body"], "user": map[string]any{"login": "overseer-bot"}})
	})

	p, _ := newTestProvider(t, mux)
	ctx := context.Background()

	id1, err := p.UpsertKeyedComment(ctx, testRepo(), "9", "plan", "first draft")
	if err != nil || id1 != "ic:500" {
		t.Fatalf("create upsert: id=%q err=%v", id1, err)
	}
	id2, err := p.UpsertKeyedComment(ctx, testRepo(), "9", "plan", "second draft")
	if err != nil || id2 != "ic:500" {
		t.Fatalf("update upsert: id=%q err=%v", id2, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(stored) != 1 || stored[0]["body"] != "<!-- overseer:key=plan -->\nsecond draft" {
		t.Fatalf("unexpected stored comments: %+v", stored)
	}
}

func TestGetProposalMergeableReviewsAndClosingIssues(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/pulls/15", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "application/vnd.github.v3.diff" {
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "diff --git a/a.go b/a.go\n+hello world\n")
			return
		}
		writeJSON(w, 200, map[string]any{
			"number":    15,
			"title":     "fix bug",
			"body":      "Fixes #10, closes #11 and resolves #10.",
			"state":     "open",
			"mergeable": false,
			"user":      map[string]any{"login": "dependabot[bot]", "type": "Bot"},
			"base":      map[string]any{"ref": "main", "sha": "base1"},
			"head":      map[string]any{"ref": "overseer/10", "sha": "head2", "repo": map[string]any{"clone_url": "https://github.com/botfork/widgets.git"}},
		})
	})
	mux.HandleFunc("/repos/acme/widgets/pulls/15/reviews", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, []map[string]any{
			// Old commit review — ignored.
			{"id": 1, "state": "CHANGES_REQUESTED", "commit_id": "head1", "submitted_at": t0, "user": map[string]any{"login": "alice"}, "author_association": "MEMBER"},
			// Superseded review — ignored.
			{"id": 2, "state": "CHANGES_REQUESTED", "commit_id": "head2", "submitted_at": t0.Add(time.Minute), "user": map[string]any{"login": "bob"}, "author_association": "MEMBER"},
			{"id": 3, "state": "APPROVED", "commit_id": "head2", "submitted_at": t0.Add(2 * time.Minute), "user": map[string]any{"login": "bob"}, "author_association": "MEMBER"},
			// Commented review after approval does not erase approval.
			{"id": 4, "state": "COMMENTED", "commit_id": "head2", "submitted_at": t0.Add(3 * time.Minute), "user": map[string]any{"login": "bob"}, "author_association": "MEMBER"},
			// Dismissed approval — ignored.
			{"id": 5, "state": "DISMISSED", "commit_id": "head2", "submitted_at": t0.Add(4 * time.Minute), "user": map[string]any{"login": "carol"}, "author_association": "MEMBER"},
		})
	})

	p, _ := newTestProvider(t, mux)
	ctx := context.Background()

	pr, err := p.GetProposal(ctx, testRepo(), "15")
	if err != nil {
		t.Fatalf("GetProposal: %v", err)
	}
	if pr.Mergeable != domain.MergeConflicting {
		t.Fatalf("expected MergeConflicting, got %s", pr.Mergeable)
	}
	if !pr.Approved || pr.ChangesRequested || !pr.ReviewedAtHead {
		t.Fatalf("unexpected review summary: approved=%v cr=%v reviewed=%v", pr.Approved, pr.ChangesRequested, pr.ReviewedAtHead)
	}
	if len(pr.ClosingIssueIDs) != 2 || pr.ClosingIssueIDs[0] != "10" || pr.ClosingIssueIDs[1] != "11" {
		t.Fatalf("unexpected closing issues: %v", pr.ClosingIssueIDs)
	}
	if pr.AuthorTrust != domain.TrustMember {
		t.Fatalf("expected allowlisted bot to be TrustMember, got %s", pr.AuthorTrust)
	}
	if pr.HeadRepoCloneURL != "https://github.com/botfork/widgets.git" {
		t.Fatalf("unexpected HeadRepoCloneURL: %s", pr.HeadRepoCloneURL)
	}

	diff, err := p.GetDiff(ctx, testRepo(), "15", 25)
	if err != nil || len(diff) > 25 || !strings.Contains(diff, "truncated") {
		t.Fatalf("unexpected diff: %q err=%v", diff, err)
	}
}

func TestCreateProposalSameRepoVsFork(t *testing.T) {
	var seenHeads []string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/pulls", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenHeads = append(seenHeads, fmt.Sprint(body["head"]))
		writeJSON(w, 201, map[string]any{"number": len(seenHeads), "title": body["title"], "state": "open"})
	})

	pSame, srv := newTestProvider(t, mux)
	if _, err := pSame.CreateProposal(context.Background(), testRepo(), vcs.CreateProposalReq{
		Title: "same", BaseBranch: "main", HeadBranch: "overseer/1",
	}); err != nil {
		t.Fatalf("CreateProposal same: %v", err)
	}

	pFork, err := New(Options{
		TokenSource: vcs.StaticTokenSource{Value: "tok"},
		BaseURL:     srv.URL,
		UseFork:     true,
		ForkOwner:   "botfork",
	})
	if err != nil {
		t.Fatalf("New fork: %v", err)
	}
	if _, err := pFork.CreateProposal(context.Background(), testRepo(), vcs.CreateProposalReq{
		Title: "fork", BaseBranch: "main", HeadBranch: "overseer/1",
	}); err != nil {
		t.Fatalf("CreateProposal fork: %v", err)
	}
	if _, err := pFork.CreateProposal(context.Background(), testRepo(), vcs.CreateProposalReq{
		Title: "fork-prefixed", BaseBranch: "main", HeadBranch: "botfork:overseer/2",
	}); err != nil {
		t.Fatalf("CreateProposal fork prefixed: %v", err)
	}

	if len(seenHeads) != 3 || seenHeads[0] != "overseer/1" || seenHeads[1] != "botfork:overseer/1" || seenHeads[2] != "botfork:overseer/2" {
		t.Fatalf("unexpected heads: %v", seenHeads)
	}
}

func TestErrorMappingAndTrustAndAppTokenStub(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/issues/1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, map[string]any{"message": "Not Found"})
	})
	mux.HandleFunc("/repos/acme/widgets/issues/2", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 401, map[string]any{"message": "Bad credentials"})
	})
	mux.HandleFunc("/repos/acme/widgets/issues/3", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "9999999999")
		writeJSON(w, 403, map[string]any{"message": "API rate limit exceeded"})
	})
	mux.HandleFunc("/repos/acme/widgets/issues/4", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 429, map[string]any{"message": "too many requests"})
	})
	mux.HandleFunc("/repos/acme/widgets/issues/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 422, map[string]any{"message": "Validation Failed"})
	})

	p, srv := newTestProvider(t, mux)
	ctx := context.Background()
	cases := []struct {
		id   domain.ItemID
		want error
	}{
		{"1", vcs.ErrNotFound},
		{"2", vcs.ErrUnauthorized},
		{"4", vcs.ErrRateLimited},
		{"5", vcs.ErrConflict},
		{"3", vcs.ErrRateLimited},
	}
	for _, tc := range cases {
		// Use a fresh client per case so go-github's cached X-RateLimit-Reset
		// from one test case does not short-circuit subsequent requests.
		cp, err := New(Options{TokenSource: vcs.StaticTokenSource{Value: "tok"}, BaseURL: srv.URL})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = cp.GetIssue(ctx, testRepo(), tc.id)
		if !errors.Is(err, tc.want) {
			t.Errorf("issue %s: expected %v, got %v", tc.id, tc.want, err)
		}
	}

	if got := p.resolveTrustUser(&gh.User{Login: gh.Ptr("OVERSEER-BOT")}, "NONE"); got != domain.TrustBot {
		t.Errorf("expected TrustBot, got %s", got)
	}
	if got := p.resolveTrustUser(&gh.User{Login: gh.Ptr("u")}, "COLLABORATOR"); got != domain.TrustCollaborator {
		t.Errorf("expected TrustCollaborator, got %s", got)
	}
	if got := p.resolveTrustUser(&gh.User{Login: gh.Ptr("trusted-alice")}, "COLLABORATOR"); got != domain.TrustMember {
		t.Errorf("expected TrustMember for trusted user, got %s", got)
	}
	if got := p.resolveTrustUser(&gh.User{Login: gh.Ptr("stranger")}, "NONE"); got != domain.TrustExternal {
		t.Errorf("expected TrustExternal, got %s", got)
	}
	if got := p.resolveTrustUser(&gh.User{Login: gh.Ptr("random-org-bot[bot]"), Type: gh.Ptr("Bot")}, "MEMBER"); got != domain.TrustExternal {
		t.Errorf("expected TrustExternal for non-allowlisted org bot, got %s", got)
	}
	pm, err := New(Options{BotLogin: "watcher", PeerBots: []string{"coder-a"}, AllowlistedBots: []string{"reviewer-bot", "watcher"}})
	if err != nil {
		t.Fatalf("New peer bots: %v", err)
	}
	if got := pm.resolveTrustUser(&gh.User{Login: gh.Ptr("coder-a")}, "MEMBER"); got != domain.TrustBot {
		t.Errorf("expected TrustBot for peer bot, got %s", got)
	}
	if got := pm.resolveTrustUser(&gh.User{Login: gh.Ptr("reviewer-bot"), Type: gh.Ptr("Bot")}, "NONE"); got != domain.TrustMember {
		t.Errorf("expected TrustMember for allowlisted reviewer bot, got %s", got)
	}
	if got := pm.resolveTrustUser(&gh.User{Login: gh.Ptr("watcher")}, "NONE"); got != domain.TrustMember {
		t.Errorf("expected TrustMember when watcher overlaps reviewer (allowlistedBots), got %s", got)
	}

	if _, err := NewAppTokenSource(AppConfig{AppID: 1, InstallationID: 2, PrivateKeyPath: "/tmp/key.pem"}); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("expected ErrNotImplemented, got %v", err)
	}
}

func TestTokenTransportStripsAuthOnCrossOriginAndDowngrade(t *testing.T) {
	var targetAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth = r.Header.Get("Authorization")
		writeJSON(w, 200, map[string]any{"number": 1, "title": "ok", "state": "open"})
	}))
	defer target.Close()

	var originAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/issues/1", func(w http.ResponseWriter, r *http.Request) {
		originAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, target.URL+"/repos/acme/widgets/issues/1", http.StatusFound)
	})

	p, _ := newTestProvider(t, mux)
	if _, err := p.GetIssue(context.Background(), testRepo(), "1"); err != nil {
		t.Fatalf("GetIssue redirect: %v", err)
	}
	if originAuth != "Bearer test-token" {
		t.Fatalf("expected auth on origin, got %q", originAuth)
	}
	if targetAuth != "" {
		t.Fatalf("expected empty auth on cross-origin redirect, got %q", targetAuth)
	}

	// Verify scheme downgrade (https -> http on same host) strips auth.
	var capturedAuth string
	rt := &tokenTransport{
		source:        vcs.StaticTokenSource{Value: "secret"},
		allowedScheme: "https",
		allowedHost:   "api.github.com",
		base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedAuth = r.Header.Get("Authorization")
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}),
	}
	req, _ := http.NewRequest(http.MethodGet, "http://api.github.com/repos/acme/widgets", nil)
	req.Header.Set("Authorization", "Bearer leaked")
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("RoundTrip downgrade: %v", err)
	}
	if capturedAuth != "" {
		t.Fatalf("expected auth stripped on scheme downgrade, got %q", capturedAuth)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSummarizeReviewsTrustAndEmptyCommented(t *testing.T) {
	p, err := New(Options{BotLogin: "overseer-bot", TrustedUsers: []string{"alice"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t0 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	mk := func(id int64, login, assoc, state, body string) *gh.PullRequestReview {
		return &gh.PullRequestReview{
			ID:                gh.Ptr(id),
			User:              &gh.User{Login: gh.Ptr(login)},
			AuthorAssociation: gh.Ptr(assoc),
			State:             gh.Ptr(state),
			Body:              gh.Ptr(body),
			CommitID:          gh.Ptr("head1"),
			SubmittedAt:       &gh.Timestamp{Time: t0.Add(time.Duration(id) * time.Minute)},
		}
	}

	// Untrusted approval and changes requested are ignored.
	app, cr, rev := p.summarizeReviews([]*gh.PullRequestReview{
		mk(1, "stranger", "NONE", "APPROVED", "lgtm"),
		mk(2, "stranger2", "FIRST_TIME_CONTRIBUTOR", "CHANGES_REQUESTED", "nope"),
	}, "head1", "coder-a")
	if app || cr || rev {
		t.Fatalf("expected untrusted reviews ignored, got app=%v cr=%v rev=%v", app, cr, rev)
	}

	// Empty COMMENTED by trusted reviewer does not mark reviewedAtHead.
	app, cr, rev = p.summarizeReviews([]*gh.PullRequestReview{
		mk(1, "alice", "MEMBER", "COMMENTED", "   "),
	}, "head1", "coder-a")
	if app || cr || rev {
		t.Fatalf("expected empty COMMENTED not to set reviewedAtHead, got app=%v cr=%v rev=%v", app, cr, rev)
	}

	// Non-empty COMMENTED by trusted reviewer sets reviewedAtHead.
	app, cr, rev = p.summarizeReviews([]*gh.PullRequestReview{
		mk(1, "alice", "MEMBER", "COMMENTED", "looks reasonable"),
	}, "head1", "coder-a")
	if app || cr || !rev {
		t.Fatalf("expected non-empty COMMENTED to set reviewedAtHead, got app=%v cr=%v rev=%v", app, cr, rev)
	}

	// TrustBot (self / peer / non-allowlisted bot) reviews are ignored.
	app, cr, rev = p.summarizeReviews([]*gh.PullRequestReview{
		mk(1, "overseer-bot", "OWNER", "APPROVED", "auto"),
	}, "head1", "coder-a")
	if app || cr || rev {
		t.Fatalf("expected TrustBot review to be ignored, got app=%v cr=%v rev=%v", app, cr, rev)
	}

	// Allowlisted reviewer bot counts toward approved and reviewedAtHead.
	prBot, err := New(Options{BotLogin: "watcher-bot", AllowlistedBots: []string{"reviewer-bot"}})
	if err != nil {
		t.Fatalf("New reviewer-bot: %v", err)
	}
	app, cr, rev = prBot.summarizeReviews([]*gh.PullRequestReview{
		mk(2, "reviewer-bot", "NONE", "APPROVED", "lgtm"),
	}, "head1", "coder-a")
	if !app || cr || !rev {
		t.Fatalf("expected allowlisted reviewer-bot to approve and mark reviewedAtHead, got app=%v cr=%v rev=%v", app, cr, rev)
	}

	// Self-review by PR author (e.g. single-bot coder == reviewer) is ignored.
	app, cr, rev = prBot.summarizeReviews([]*gh.PullRequestReview{
		mk(3, "reviewer-bot", "NONE", "COMMENTED", "downgraded request_changes"),
	}, "head1", "reviewer-bot")
	if app || cr || rev {
		t.Fatalf("expected self-review by PR author to be ignored, got app=%v cr=%v rev=%v", app, cr, rev)
	}
}

func TestUpsertKeyedCommentAuthorCheckAndKeyValidation(t *testing.T) {
	var edited bool
	var createdCount int
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/issues/11/comments", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, 200, []map[string]any{
				{"id": 10, "body": "<!-- overseer:key=plan -->\nspoofed", "user": map[string]any{"login": "attacker"}},
			})
		case http.MethodPost:
			createdCount++
			writeJSON(w, 201, map[string]any{"id": 20, "body": "created"})
		}
	})
	mux.HandleFunc("/repos/acme/widgets/issues/comments/10", func(w http.ResponseWriter, r *http.Request) {
		edited = true
		writeJSON(w, 200, map[string]any{"id": 10})
	})

	p, _ := newTestProvider(t, mux)
	ctx := context.Background()

	for _, badKey := range []string{"bad-->key", "bad key", "bad\tkey", "bad\nkey"} {
		if _, err := p.UpsertKeyedComment(ctx, testRepo(), "11", badKey, "body"); err == nil {
			t.Errorf("expected error for invalid key %q", badKey)
		}
	}

	id, err := p.UpsertKeyedComment(ctx, testRepo(), "11", "plan", "real")
	if err != nil {
		t.Fatalf("UpsertKeyedComment: %v", err)
	}
	if edited {
		t.Fatal("must not edit another user's comment with matching marker")
	}
	if createdCount != 1 || id != "ic:20" {
		t.Fatalf("expected new comment ic:20, got id=%q created=%d", id, createdCount)
	}
}

func TestLinkedProposalIDs(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/issues/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"number": 5, "title": "bug", "state": "open"})
	})
	mux.HandleFunc("/repos/acme/widgets/issues/5/timeline", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, []map[string]any{
			{"event": "labeled"},
			// Open PR (included).
			{"event": "cross-referenced", "source": map[string]any{
				"issue": map[string]any{"number": 50, "state": "open", "pull_request": map[string]any{"url": "https://example.com/50"}},
			}},
			// Duplicate open PR (deduplicated).
			{"event": "cross-referenced", "source": map[string]any{
				"issue": map[string]any{"number": 50, "state": "open", "pull_request": map[string]any{"url": "https://example.com/50"}},
			}},
			// Closed PR (excluded).
			{"event": "cross-referenced", "source": map[string]any{
				"issue": map[string]any{"number": 51, "state": "closed", "pull_request": map[string]any{"url": "https://example.com/51"}},
			}},
			// Merged PR (excluded).
			{"event": "cross-referenced", "source": map[string]any{
				"issue": map[string]any{"number": 52, "state": "open", "pull_request": map[string]any{"url": "https://example.com/52", "merged_at": "2026-01-01T00:00:00Z"}},
			}},
			// Plain issue, not a PR (excluded).
			{"event": "cross-referenced", "source": map[string]any{
				"issue": map[string]any{"number": 53, "state": "open"},
			}},
		})
	})

	p, _ := newTestProvider(t, mux)
	iss, err := p.GetIssue(context.Background(), testRepo(), "5")
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if len(iss.LinkedProposalIDs) != 1 || iss.LinkedProposalIDs[0] != "50" {
		t.Fatalf("expected LinkedProposalIDs=[50], got %v", iss.LinkedProposalIDs)
	}
}

func TestGetDiffBoundedRead(t *testing.T) {
	var bytesRead atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/widgets/pulls/99", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/vnd.github.v3.diff" {
			t.Errorf("unexpected Accept: %q", r.Header.Get("Accept"))
		}
		w.WriteHeader(200)
		chunk := []byte(strings.Repeat("x", 1024))
		for i := 0; i < 1024; i++ {
			n, err := w.Write(chunk)
			bytesRead.Add(int64(n))
			if err != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	})

	p, _ := newTestProvider(t, mux)
	diff, err := p.GetDiff(context.Background(), testRepo(), "99", 40)
	if err != nil {
		t.Fatalf("GetDiff: %v", err)
	}
	if len(diff) > 40 || !strings.Contains(diff, "truncated") {
		t.Fatalf("expected truncated diff <= 40 bytes, got %q (len=%d)", diff, len(diff))
	}
}

func TestETagTransportLRUAndTotalBytesCap(t *testing.T) {
	rt := newETagTransport(http.DefaultTransport, 2)
	rt.put(&cacheEntry{key: "a", etag: "1", body: []byte("1234")})
	rt.put(&cacheEntry{key: "b", etag: "2", body: []byte("1234")})
	// Touch "a" so "b" becomes LRU.
	if rt.get("a") == nil {
		t.Fatal("expected hit for a")
	}
	rt.put(&cacheEntry{key: "c", etag: "3", body: []byte("1234")})
	if rt.get("b") != nil {
		t.Fatal("expected b (LRU) to be evicted")
	}
	if rt.get("a") == nil || rt.get("c") == nil {
		t.Fatal("expected a and c to remain cached")
	}

	// Total bytes cap.
	rtBytes := newETagTransport(http.DefaultTransport, 100)
	rtBytes.maxTotalBytes = 10
	rtBytes.put(&cacheEntry{key: "k1", etag: "1", body: []byte("12345")})
	rtBytes.put(&cacheEntry{key: "k2", etag: "2", body: []byte("12345")})
	rtBytes.put(&cacheEntry{key: "k3", etag: "3", body: []byte("12345")})
	if rtBytes.totalBytes > 10 {
		t.Fatalf("expected totalBytes <= 10, got %d", rtBytes.totalBytes)
	}
	if rtBytes.get("k1") != nil {
		t.Fatal("expected k1 to be evicted when over maxTotalBytes")
	}
	if rtBytes.get("k2") == nil || rtBytes.get("k3") == nil {
		t.Fatal("expected k2 and k3 to remain cached")
	}
	// Oversized entry is not cached.
	rtBytes.put(&cacheEntry{key: "huge", etag: "4", body: []byte("01234567890")})
	if rtBytes.get("huge") != nil {
		t.Fatal("expected entry larger than maxTotalBytes not to be cached")
	}
}

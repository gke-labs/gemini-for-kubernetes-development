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

package fake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/domain"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs"
)

func testRepo() domain.RepoRef {
	return domain.RepoRef{Host: "github.com", Owner: "acme", Name: "widgets"}
}

func TestIssuesAndProposalsFiltering(t *testing.T) {
	ctx := context.Background()
	repo := testRepo()
	p := New("overseer-bot")

	p.AddIssue(repo, domain.Issue{ID: "2", Title: "two", Author: "alice", Labels: []string{"overseer"}})
	p.AddIssue(repo, domain.Issue{ID: "1", Title: "one", Author: "bob", Labels: []string{"overseer/plan"}})
	p.AddIssue(repo, domain.Issue{ID: "3", Title: "three", State: "closed", Author: "alice", Labels: []string{"overseer"}})
	p.AddIssue(repo, domain.Issue{ID: "10", Title: "ten", Author: "alice", Labels: []string{"unrelated"}})

	got, err := p.ListIssues(ctx, repo, vcs.ListFilter{Labels: []string{"overseer", "overseer/plan"}})
	if err != nil {
		t.Fatalf("ListIssues: %v", err)
	}
	if len(got) != 2 || got[0].ID != "1" || got[1].ID != "2" {
		t.Fatalf("unexpected open issues: %+v", got)
	}

	gotAll, err := p.ListIssues(ctx, repo, vcs.ListFilter{State: "all", Author: "ALICE", Labels: []string{"overseer"}})
	if err != nil {
		t.Fatalf("ListIssues all: %v", err)
	}
	if len(gotAll) != 2 || gotAll[0].ID != "2" || gotAll[1].ID != "3" {
		t.Fatalf("unexpected all alice issues: %+v", gotAll)
	}

	if _, err := p.GetIssue(ctx, repo, "999"); !errors.Is(err, vcs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	p.AddProposal(repo, domain.Proposal{ID: "11", Title: "pr1", Author: "overseer-bot", Labels: []string{"overseer/review"}, HeadBranch: "overseer/1", HeadSHA: "aaa"})
	p.AddProposal(repo, domain.Proposal{ID: "12", Title: "pr2", Author: "alice", Labels: []string{"overseer/review"}})
	prs, err := p.ListProposals(ctx, repo, vcs.ListFilter{Author: "overseer-bot"})
	if err != nil {
		t.Fatalf("ListProposals: %v", err)
	}
	if len(prs) != 1 || prs[0].ID != "11" {
		t.Fatalf("unexpected proposals: %+v", prs)
	}
}

func TestCommentsUpsertAndReplies(t *testing.T) {
	ctx := context.Background()
	repo := testRepo()
	p := New("overseer-bot")

	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.AddComment(repo, "5", domain.Comment{ID: "ic:10", Author: "alice", Body: "later", CreatedAt: t0.Add(2 * time.Minute)})
	p.AddComment(repo, "5", domain.Comment{ID: "rc:2", Kind: domain.CommentInline, Author: "bob", Body: "first", CreatedAt: t0})

	p.SetNow(func() time.Time { return t0.Add(time.Minute) })
	id1, err := p.UpsertKeyedComment(ctx, repo, "5", "plan", "v1")
	if err != nil {
		t.Fatalf("UpsertKeyedComment create: %v", err)
	}
	id2, err := p.UpsertKeyedComment(ctx, repo, "5", "plan", "v2")
	if err != nil {
		t.Fatalf("UpsertKeyedComment update: %v", err)
	}
	if id1 != id2 {
		t.Fatalf("expected same comment ID on upsert update: %s vs %s", id1, id2)
	}
	if body, ok := p.GetKeyedComment(repo, "5", "plan"); !ok || body != "v2" {
		t.Fatalf("unexpected recorded keyed comment: %q (ok=%v)", body, ok)
	}

	replyID, err := p.ReplyToComment(ctx, repo, "5", "rc:2", "fixed")
	if err != nil || !strings.HasPrefix(string(replyID), "rc:") {
		t.Fatalf("expected rc: reply ID, got %q err=%v", replyID, err)
	}
	convReplyID, err := p.ReplyToComment(ctx, repo, "5", "ic:10", "thanks")
	if err != nil || !strings.HasPrefix(string(convReplyID), "ic:") {
		t.Fatalf("expected ic: reply ID, got %q err=%v", convReplyID, err)
	}
	if _, err := p.ReplyToComment(ctx, repo, "5", "bad:1", "nope"); err == nil {
		t.Fatal("expected error for unknown prefix")
	}

	comments, err := p.ListComments(ctx, repo, "5")
	if err != nil {
		t.Fatalf("ListComments: %v", err)
	}
	if len(comments) != 5 {
		t.Fatalf("expected 5 comments, got %d", len(comments))
	}
	if comments[0].ID != "rc:2" || comments[1].ID != id1 || comments[4].ID != "ic:10" {
		t.Fatalf("unexpected sort order: %+v", comments)
	}
	if !strings.Contains(comments[1].Body, "<!-- overseer:key=plan -->") || !strings.Contains(comments[1].Body, "v2") {
		t.Fatalf("unexpected keyed comment body: %q", comments[1].Body)
	}
}

func TestPushBundleLeaseAndProposalUpdate(t *testing.T) {
	ctx := context.Background()
	repo := testRepo()
	p := New("overseer-bot")

	sha1, err := p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:         repo,
		BaseBranch:   "main",
		TargetBranch: "overseer/7",
		BundleBytes:  []byte("fake-bundle-1"),
	})
	if err != nil || len(sha1) != 40 {
		t.Fatalf("initial PushBundle: sha=%q err=%v", sha1, err)
	}

	pr, err := p.CreateProposal(ctx, repo, vcs.CreateProposalReq{
		Title:      "Fix #7",
		BaseBranch: "main",
		HeadBranch: "overseer/7",
	})
	if err != nil {
		t.Fatalf("CreateProposal: %v", err)
	}
	if pr.HeadSHA != sha1 {
		t.Fatalf("expected PR HeadSHA=%s, got %s", sha1, pr.HeadSHA)
	}

	// Stale expected SHA -> ErrConflict.
	_, err = p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:            repo,
		TargetBranch:    "overseer/7",
		ExpectedHeadSHA: "stale",
		BundleBytes:     []byte("fake-bundle-2"),
	})
	if !errors.Is(err, vcs.ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}

	// Matching expected SHA -> succeeds and updates PR HeadSHA.
	sha2, err := p.PushBundle(ctx, vcs.PushBundleReq{
		Repo:            repo,
		TargetBranch:    "overseer/7",
		ExpectedHeadSHA: sha1,
		BundleBytes:     []byte("fake-bundle-2"),
	})
	if err != nil || sha2 == sha1 {
		t.Fatalf("second PushBundle: sha=%q err=%v", sha2, err)
	}
	gotPR, err := p.GetProposal(ctx, repo, pr.ID)
	if err != nil || gotPR.HeadSHA != sha2 {
		t.Fatalf("expected updated PR HeadSHA=%s, got %s err=%v", sha2, gotPR.HeadSHA, err)
	}
	if len(p.GetPushedBundles()) != 2 {
		t.Fatalf("expected 2 recorded bundles, got %d", len(p.GetPushedBundles()))
	}
}

func TestLabelsReviewsChecksDiffAndConcurrency(t *testing.T) {
	ctx := context.Background()
	repo := testRepo()
	p := New("overseer-bot")

	p.AddProposal(repo, domain.Proposal{ID: "1", HeadSHA: "abc", Labels: []string{"overseer"}})
	if err := p.AddLabels(ctx, repo, "1", "OVERSEER", "overseer/ready"); err != nil {
		t.Fatalf("AddLabels: %v", err)
	}
	if err := p.RemoveLabels(ctx, repo, "1", "overseer"); err != nil {
		t.Fatalf("RemoveLabels: %v", err)
	}
	pr, _ := p.GetProposal(ctx, repo, "1")
	if len(pr.Labels) != 1 || pr.Labels[0] != "overseer/ready" {
		t.Fatalf("unexpected labels: %v", pr.Labels)
	}

	if err := p.SubmitReview(ctx, repo, "1", vcs.ReviewSubmission{
		HeadSHA: "abc",
		Verdict: domain.VerdictApprove,
		Summary: "lgtm",
	}); err != nil {
		t.Fatalf("SubmitReview: %v", err)
	}
	pr, _ = p.GetProposal(ctx, repo, "1")
	if !pr.Approved || !pr.ReviewedAtHead || pr.ChangesRequested {
		t.Fatalf("unexpected review flags: %+v", pr)
	}

	p.SetChecks(repo, "abc", domain.CheckSummary{State: domain.CheckGreen})
	chk, _ := p.GetChecks(ctx, repo, "abc")
	if chk.State != domain.CheckGreen {
		t.Fatalf("unexpected checks: %+v", chk)
	}
	noneChk, _ := p.GetChecks(ctx, repo, "missing")
	if noneChk.State != domain.CheckNone {
		t.Fatalf("expected CheckNone, got %+v", noneChk)
	}

	p.SetDiff(repo, "1", strings.Repeat("x", 100))
	diff, _ := p.GetDiff(ctx, repo, "1", 40)
	if len(diff) > 40 || !strings.Contains(diff, "truncated") {
		t.Fatalf("unexpected truncated diff: %q (len=%d)", diff, len(diff))
	}

	// Concurrent reads/writes to verify race-safety.
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, _ = p.PostComment(ctx, repo, "1", fmt.Sprintf("msg-%d", n))
			_, _ = p.ListComments(ctx, repo, "1")
		}(i)
	}
	wg.Wait()
}

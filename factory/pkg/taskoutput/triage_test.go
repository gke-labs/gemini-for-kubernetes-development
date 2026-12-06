package taskoutput

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	githubv39 "github.com/google/go-github/v39/github"
)

// fakeTriageGitHub is o/r's issues 1-99 for close and block: their state,
// comments, the closes asked for and the "blocked by" dependencies.
type fakeTriageGitHub struct {
	mu       sync.Mutex
	state    map[int]string
	comments map[int][]string
	closes   []string // "#n reason" or "#n duplicate id"
	blocked  map[int][]int
	posted   []string // blocked_by bodies posted
	// prs are the pull requests: their author and state; closingRefs the
	// open ones that would close issue 12.
	prs         map[int]*fakePR
	closingRefs []int
	prClosed    []int
}

type fakePR struct {
	author, state string
	updated       time.Time
	app           bool // a GitHub App's: GitHub's Bot type
}

func (f *fakeTriageGitHub) client(t *testing.T) *githubv39.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/issues/{n}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		n, _ := strconv.Atoi(r.PathValue("n"))
		if r.Method == http.MethodPatch {
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["state"] == "closed" {
				f.state[n] = "closed"
				f.closes = append(f.closes, fmt.Sprintf("#%d %s", n, req["state_reason"]))
			}
		}
		state := f.state[n]
		if state == "" {
			state = "open"
		}
		fmt.Fprintf(w, `{"number":%d,"id":%d,"node_id":"I_%d","state":%q}`, n, 1000+n, n, state)
	})
	mux.HandleFunc("/repos/o/r/issues/{n}/comments", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		n, _ := strconv.Atoi(r.PathValue("n"))
		if r.Method == http.MethodPost {
			var c githubv39.IssueComment
			_ = json.NewDecoder(r.Body).Decode(&c)
			f.comments[n] = append(f.comments[n], c.GetBody())
			fmt.Fprint(w, `{}`)
			return
		}
		out := []map[string]string{}
		for _, b := range f.comments[n] {
			out = append(out, map[string]string{"body": b})
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/repos/o/r/issues/{n}/dependencies/blocked_by", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		n, _ := strconv.Atoi(r.PathValue("n"))
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			f.posted = append(f.posted, strings.TrimSpace(string(b)))
			var req struct {
				IssueID int `json:"issue_id"`
			}
			_ = json.Unmarshal(b, &req)
			f.blocked[n] = append(f.blocked[n], req.IssueID-1000)
			fmt.Fprint(w, `{}`)
			return
		}
		out := []map[string]int{}
		for _, b := range f.blocked[n] {
			out = append(out, map[string]int{"number": b})
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/repos/o/r/pulls/{n}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		n, _ := strconv.Atoi(r.PathValue("n"))
		pr := f.prs[n]
		if pr == nil {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPatch {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["state"] == "closed" {
				pr.state = "closed"
				f.prClosed = append(f.prClosed, n)
			}
		}
		fmt.Fprintf(w, `{"number":%d,"state":%q,"html_url":"https://github.com/o/r/pull/%d","user":{"login":%q}}`, n, pr.state, n, pr.author)
	})
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var q struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		if strings.Contains(q.Query, "closedByPullRequestsReferences") {
			nodes := []map[string]any{}
			for _, n := range f.closingRefs {
				if pr := f.prs[n]; pr != nil && pr.state == "open" {
					nodes = append(nodes, map[string]any{"number": n, "updatedAt": pr.updated.Format(time.RFC3339), "author": map[string]string{"login": pr.author, "__typename": map[bool]string{true: "Bot", false: "User"}[pr.app]}})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": map[string]any{"issue": map[string]any{"closedByPullRequestsReferences": map[string]any{"nodes": nodes}}}}})
			return
		}
		if !strings.Contains(q.Query, "closeIssue") || !strings.Contains(q.Query, "DUPLICATE") {
			t.Errorf("graphql query %q", q.Query)
		}
		n, _ := strconv.Atoi(strings.TrimPrefix(fmt.Sprint(q.Variables["id"]), "I_"))
		f.state[n] = "closed"
		f.closes = append(f.closes, fmt.Sprintf("#%d duplicate %s", n, q.Variables["dup"]))
		fmt.Fprint(w, `{"data":{"closeIssue":{"issue":{"state":"CLOSED"}}}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	gh := githubv39.NewClient(nil)
	gh.BaseURL, _ = url.Parse(srv.URL + "/")
	return gh
}

func newFakeTriage() *fakeTriageGitHub {
	return &fakeTriageGitHub{state: map[int]string{}, comments: map[int][]string{}, blocked: map[int][]int{}, prs: map[int]*fakePR{}}
}

func triageDocWith(t *testing.T, fields string) *Document {
	t.Helper()
	raw := "triage:\n  assessment: Already done.\n" + fields
	doc, err := Wrap("Triage", raw, Target{URL: "https://github.com/o/r/issues/12"}, Source{Task: "recipe-issue-triage-12", Recipe: "issue-triage"})
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}
	doc.Comment = &CommentOptions{Prefix: "/overseer-ignore"}
	return doc
}

func TestTriageFieldsParseAndValidate(t *testing.T) {
	doc := triageDocWith(t, "  outcome: close-duplicate\n  close: duplicate\n  duplicate_of: 7\n  blocked_by: [3, 4]\n  partially_implemented_by: [5]\n  related: [6]\n")
	tr, err := doc.TriageSpec()
	if err != nil {
		t.Fatal(err)
	}
	if tr.Outcome != "close-duplicate" || tr.Close != "duplicate" || tr.DuplicateOf != 7 || len(tr.BlockedBy) != 2 || tr.PartiallyImplementedBy[0] != 5 || tr.Related[0] != 6 {
		t.Errorf("triage %+v", tr)
	}
	for _, bad := range []string{
		"  close: wontfix\n",
		"  close: duplicate\n",
		"  outcome: Greenfield Graph\n",
		"  blocked_by: [0]\n",
		"  related: [-2]\n",
		"  blocked_by: [1,2,3,4,5,6,7,8,9,10,11]\n",
	} {
		raw := "triage:\n  assessment: x\n" + bad
		if _, err := Wrap("Triage", raw, Target{URL: "https://github.com/o/r/issues/12"}, Source{}); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestCloseActionsAreOptIn(t *testing.T) {
	for _, a := range DefaultActions("Triage") {
		if a.Verb == "close" || a.Verb == "block" {
			t.Errorf("Triage offers %s by default", a.Verb)
		}
	}
	if err := ValidateActions("Triage", []Action{{Verb: "close"}, {Verb: "block"}}); err != nil {
		t.Error(err)
	}
	if err := ValidateActions("Plan", []Action{{Verb: "close"}}); err == nil {
		t.Error("a Plan takes close")
	}
}

func TestApplyCloseReasons(t *testing.T) {
	for _, tc := range []struct{ fields, close, note string }{
		{"  close: completed\n", "#12 completed", "Closed by triage as completed."},
		{"  close: not_planned\n", "#12 not_planned", "Closed by triage as not planned."},
		{"  close: duplicate\n  duplicate_of: 7\n", "#12 duplicate I_7", "Closed by triage as a duplicate of #7."},
	} {
		f := newFakeTriage()
		gh := f.client(t)
		doc := triageDocWith(t, tc.fields)
		var out bytes.Buffer
		if err := ApplyAction(context.Background(), gh, doc, "close", false, &out); err == nil {
			t.Errorf("%s: close applied without being offered", tc.close)
		}
		doc.Actions = []Action{{Verb: "close"}}
		if err := ApplyAction(context.Background(), gh, doc, "close", false, &out); err != nil {
			t.Fatalf("%s: %v", tc.close, err)
		}
		if len(f.closes) != 1 || f.closes[0] != tc.close {
			t.Errorf("closes %v, want %s", f.closes, tc.close)
		}
		c := f.comments[12]
		if len(c) != 1 || !strings.HasPrefix(c[0], "/overseer-ignore") || !strings.Contains(c[0], tc.note) || !strings.Contains(c[0], "please reopen") {
			t.Errorf("comments %q", c)
		}
		// Again: closed and said; nothing more.
		if err := ApplyAction(context.Background(), gh, doc, "close", false, &out); err != nil {
			t.Fatal(err)
		}
		if len(f.closes) != 1 || len(f.comments[12]) != 1 {
			t.Errorf("second apply: closes %v comments %d", f.closes, len(f.comments[12]))
		}
	}
}

// A person reopened the issue after triage closed it: applying again
// leaves it open.
func TestApplyCloseLeavesAReopenedIssue(t *testing.T) {
	f := newFakeTriage()
	gh := f.client(t)
	doc := triageDocWith(t, "  close: completed\n")
	doc.Actions = []Action{{Verb: "close"}}
	var out bytes.Buffer
	if err := ApplyAction(context.Background(), gh, doc, "close", false, &out); err != nil {
		t.Fatal(err)
	}
	f.state[12] = "open"
	if err := ApplyAction(context.Background(), gh, doc, "close", false, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.closes) != 1 || f.state[12] != "open" || !strings.Contains(out.String(), "reopened") {
		t.Errorf("closes %v state %s out %s", f.closes, f.state[12], out.String())
	}
}

// Closed by someone else: the note is still said once (it may be ours,
// whose note did not get posted).
func TestApplyCloseAlreadyClosedAndDryRun(t *testing.T) {
	f := newFakeTriage()
	gh := f.client(t)
	doc := triageDocWith(t, "  close: completed\n")
	doc.Actions = []Action{{Verb: "close"}}
	var out bytes.Buffer
	if err := ApplyAction(context.Background(), gh, doc, "close", true, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.closes) != 0 || len(f.comments[12]) != 0 || !strings.Contains(out.String(), "Would close") {
		t.Errorf("dry run wrote: closes %v comments %v out %s", f.closes, f.comments[12], out.String())
	}
	f.state[12] = "closed"
	if err := ApplyAction(context.Background(), gh, doc, "close", false, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.closes) != 0 || len(f.comments[12]) != 1 {
		t.Errorf("closes %v comments %v", f.closes, f.comments[12])
	}
}

func TestApplyCloseNothingAndSelf(t *testing.T) {
	f := newFakeTriage()
	gh := f.client(t)
	doc := triageDocWith(t, "")
	doc.Actions = []Action{{Verb: "close"}}
	if err := ApplyAction(context.Background(), gh, doc, "close", false, io.Discard); err != nil {
		t.Fatal(err)
	}
	doc = triageDocWith(t, "  close: duplicate\n  duplicate_of: 12\n")
	doc.Actions = []Action{{Verb: "close"}}
	if err := ApplyAction(context.Background(), gh, doc, "close", false, io.Discard); err == nil {
		t.Error("closed as a duplicate of itself")
	}
	if len(f.closes) != 0 || len(f.comments[12]) != 0 {
		t.Errorf("closes %v comments %v", f.closes, f.comments[12])
	}
}

func TestApplyBlock(t *testing.T) {
	f := newFakeTriage()
	gh := f.client(t)
	f.blocked[12] = []int{3}
	doc := triageDocWith(t, "  blocked_by: [3, 4]\n")
	doc.Actions = []Action{{Verb: "block"}}
	var out bytes.Buffer
	if err := ApplyAction(context.Background(), gh, doc, "block", true, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.posted) != 0 {
		t.Errorf("dry run posted %v", f.posted)
	}
	if err := ApplyAction(context.Background(), gh, doc, "block", false, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.posted) != 1 || f.posted[0] != `{"issue_id":1004}` {
		t.Errorf("posted %v", f.posted)
	}
	if err := ApplyAction(context.Background(), gh, doc, "block", false, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.posted) != 1 {
		t.Errorf("second apply posted %v", f.posted)
	}
	self := triageDocWith(t, "  blocked_by: [12]\n")
	self.Actions = []Action{{Verb: "block"}}
	if err := ApplyAction(context.Background(), gh, self, "block", false, &out); err == nil {
		t.Error("blocked by itself")
	}
}

// Closing an issue settles the open pull requests that would close it:
// the pool's closed with a comment, a person's commented on and left open,
// a closed one or one that does not close it left alone; applied again,
// nothing more.
func TestApplyCloseSettlesItsPullRequests(t *testing.T) {
	f := newFakeTriage()
	gh := f.client(t)
	old := time.Now().Add(-200 * 24 * time.Hour)
	f.prs[40] = &fakePR{author: "hopper-coder-bot", state: "open", updated: old}
	f.prs[41] = &fakePR{author: "contributor", state: "open", updated: old}
	f.prs[42] = &fakePR{author: "hopper-coder-bot", state: "open", updated: old} // does not close #12
	f.prs[43] = &fakePR{author: "hopper-coder-bot", state: "closed", updated: old}
	f.closingRefs = []int{40, 41, 43}
	doc := triageDocWith(t, "  close: not_planned\n")
	doc.Actions = []Action{{Verb: "close"}}
	ctx := WithPool(context.Background(), []string{"Hopper-Coder-Bot"})
	var out bytes.Buffer
	if err := ApplyAction(ctx, gh, doc, "close", true, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.prClosed) != 0 || len(f.comments[40])+len(f.comments[41]) != 0 {
		t.Fatalf("dry run wrote: closed %v", f.prClosed)
	}
	if err := ApplyAction(ctx, gh, doc, "close", false, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.prClosed) != 1 || f.prClosed[0] != 40 {
		t.Errorf("closed PRs %v, want [40]", f.prClosed)
	}
	if c := f.comments[40]; len(c) != 1 || !strings.Contains(c[0], "Closing this pull request: #12") || !strings.HasPrefix(c[0], "/overseer-ignore") {
		t.Errorf("pool PR comments %q", c)
	}
	if c := f.comments[41]; len(c) != 1 || !strings.Contains(c[0], "left open") || f.prs[41].state != "open" {
		t.Errorf("person's PR: comments %q state %s", c, f.prs[41].state)
	}
	if len(f.comments[42])+len(f.comments[43]) != 0 {
		t.Errorf("touched a PR that does not close #12: %v %v", f.comments[42], f.comments[43])
	}
	if err := ApplyAction(ctx, gh, doc, "close", false, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.prClosed) != 1 || len(f.comments[41]) != 1 || len(f.comments[12]) != 1 {
		t.Errorf("second apply: closed %v, #41 comments %d, #12 comments %d", f.prClosed, len(f.comments[41]), len(f.comments[12]))
	}
}

// An issue a pull request updated within ActivePRDays would close is being
// worked on: close leaves it, and its pull requests, as they are.
func TestApplyCloseLeavesAnIssueWithAnActivePR(t *testing.T) {
	f := newFakeTriage()
	gh := f.client(t)
	f.prs[40] = &fakePR{author: "contributor", state: "open", updated: time.Now().Add(-10 * 24 * time.Hour)}
	f.prs[41] = &fakePR{author: "hopper-coder-bot", state: "open", updated: time.Now().Add(-300 * 24 * time.Hour)}
	f.closingRefs = []int{41, 40}
	doc := triageDocWith(t, "  close: duplicate\n  duplicate_of: 7\n")
	doc.Actions = []Action{{Verb: "close"}}
	var out bytes.Buffer
	if err := ApplyAction(WithPool(context.Background(), []string{"hopper-coder-bot"}), gh, doc, "close", false, &out); err != nil {
		t.Fatal(err)
	}
	if len(f.closes) != 0 || len(f.prClosed) != 0 || len(f.comments[12])+len(f.comments[40])+len(f.comments[41]) != 0 {
		t.Errorf("closed %v, PRs %v, comments %v", f.closes, f.prClosed, f.comments)
	}
	if !strings.Contains(out.String(), "Not closing") || !strings.Contains(out.String(), "#40") {
		t.Errorf("out %s", out.String())
	}
}

// A bot's pull request is closed whether or not the pool names it: a GitHub
// App's, or an account named -bot or -robot; any other is left open.
func TestApplyCloseTellsBotsByName(t *testing.T) {
	f := newFakeTriage()
	gh := f.client(t)
	old := time.Now().Add(-200 * 24 * time.Hour)
	f.prs[40] = &fakePR{author: "codebot-robot", state: "open", updated: old}
	f.prs[41] = &fakePR{author: "Renovate-Bot", state: "open", updated: old}
	f.prs[42] = &fakePR{author: "dependabot", state: "open", updated: old, app: true}
	f.prs[43] = &fakePR{author: "robertcodebot", state: "open", updated: old}
	f.closingRefs = []int{40, 41, 42, 43}
	doc := triageDocWith(t, "  close: completed\n")
	doc.Actions = []Action{{Verb: "close"}}
	if err := ApplyAction(context.Background(), gh, doc, "close", false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.prClosed, []int{40, 41, 42}) || f.prs[43].state != "open" || len(f.comments[43]) != 1 {
		t.Errorf("closed %v; #43 %s with %d comments", f.prClosed, f.prs[43].state, len(f.comments[43]))
	}
}

package graph

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"

	githubv39 "github.com/google/go-github/v39/github"
)

func TestAssessRequestRoundTrip(t *testing.T) {
	a := AssessRequest{Step: "mockgcp", Recipe: "assess-brownfield-mockgcp", Head: "4c0d2ded"}
	got, ok := ParseAssessRequest("Assessing.\n\n" + a.Marker())
	if !ok || !reflect.DeepEqual(got, a) {
		t.Errorf("ParseAssessRequest(Marker()) = %+v, %v", got, ok)
	}
	for name, body := range map[string]string{
		"none":          "nothing",
		"no recipe":     "<!-- factory:graph-assess step=mockgcp head=4c0d2ded -->",
		"a bad recipe":  "<!-- factory:graph-assess step=mockgcp recipe=../evil head=4c0d2ded -->",
		"a bad head":    "<!-- factory:graph-assess step=mockgcp recipe=a head=main -->",
		"a bad step id": "<!-- factory:graph-assess step=Mock recipe=a head=4c0d2ded -->",
	} {
		if got, ok := ParseAssessRequest(body); ok {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// Only the watcher's own latest keyed comment asks, and only for the
// PR's head.
func TestAssessRecipe(t *testing.T) {
	keyed := func(author, recipe, head string) *githubv39.IssueComment {
		body := AssessRequest{Step: "mockgcp", Recipe: recipe, Head: head}.Marker() + "\n<!-- factory:comment key=graph-assess v=1 -->"
		return &githubv39.IssueComment{Body: githubv39.String(body), User: &githubv39.User{Login: githubv39.String(author)}}
	}
	const head = "4c0d2ded0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name     string
		comments []*githubv39.IssueComment
		want     string
	}{
		{"the watcher's, at the head", []*githubv39.IssueComment{keyed("watcher", "assess-x", "4c0d2ded")}, "assess-x"},
		{"the latest wins", []*githubv39.IssueComment{keyed("watcher", "assess-old", "4c0d2ded"), keyed("watcher", "assess-x", "4c0d2ded")}, "assess-x"},
		{"an earlier head", []*githubv39.IssueComment{keyed("watcher", "assess-x", "1111111")}, ""},
		{"someone else's", []*githubv39.IssueComment{keyed("mallory", "assess-x", "4c0d2ded")}, ""},
		{"someone else's after the watcher's", []*githubv39.IssueComment{keyed("watcher", "assess-x", "4c0d2ded"), keyed("mallory", "evil", "4c0d2ded")}, "assess-x"},
		{"a marker without the key", []*githubv39.IssueComment{{Body: githubv39.String(AssessRequest{Step: "s", Recipe: "x", Head: "4c0d2ded"}.Marker()), User: &githubv39.User{Login: githubv39.String("watcher")}}}, ""},
		{"none", nil, ""},
	} {
		if got := AssessRecipe(tc.comments, "watcher", head); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A request's inputs travel base64'd in the marker and come back whole.
func TestAssessRequestInputs(t *testing.T) {
	in := map[string]string{"mode": "tf-field", "code_paths": "apis/,pkg/controller/direct/,go.mod", "skill": ".gemini/skills/assess-tf-field/SKILL.md"}
	a := AssessRequest{Step: "verify-direct", Recipe: "assess-controller", Head: "1111111111111111111111111111111111111111", Inputs: in}
	m := a.Marker()
	if strings.Contains(m[4:len(m)-3], ">") || strings.Count(m, " inputs=") != 1 {
		t.Fatalf("marker: %s", m)
	}
	got, ok := ParseAssessRequest("x\n" + m + "\n")
	if !ok || got.Recipe != a.Recipe || len(got.Inputs) != 3 || got.Inputs["code_paths"] != in["code_paths"] {
		t.Errorf("round trip: %+v %v", got, ok)
	}
	if a.Marker() != m {
		t.Error("marker not stable")
	}
	// Bad base64, or a bad name inside: no request at all.
	for _, bad := range []string{"inputs=!!!", "inputs=" + base64.RawStdEncoding.EncodeToString([]byte(`{"Bad Name":"x"}`))} {
		if _, ok := ParseAssessRequest("<!-- factory:graph-assess step=s recipe=r head=abcdef1 " + bad + " -->"); ok {
			t.Errorf("%s: parsed", bad)
		}
	}
	// No inputs: the marker is as before.
	a.Inputs = nil
	if strings.Contains(a.Marker(), "inputs") {
		t.Error("an empty inputs")
	}
}

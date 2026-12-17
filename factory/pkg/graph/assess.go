package graph

import (
	"fmt"
	"regexp"
	"strings"

	githubv39 "github.com/google/go-github/v39/github"
)

// AssessKey is the key of the comment the reconciler asks for a step's
// assessment with, on the step's PR (design/issue-graph-v1alpha2.md §5.2):
// one per PR, edited in place, carrying the request and the grades.
const AssessKey = "graph-assess"

// AssessRequest is the reconciler's ask: assess the PR's push for step
// Step with recipe Recipe, at head Head.
type AssessRequest struct {
	Step   string
	Recipe string
	Head   string
}

var (
	assessRequestRE = regexp.MustCompile(`<!--\s*factory:graph-assess\s+([^>]*?)\s*-->`)
	assessKeyRE     = regexp.MustCompile(`<!-- factory:comment key=` + AssessKey + ` v=\d+ -->`)
	// recipeRE is a recipe's name (.agents/recipes/<name>.yaml), as a
	// rule's run.recipe must be: nothing else reaches the runner.
	recipeRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	shaRE    = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

// Marker is the request as the keyed comment carries it.
func (a AssessRequest) Marker() string {
	return fmt.Sprintf("<!-- factory:graph-assess step=%s recipe=%s head=%s -->", a.Step, a.Recipe, a.Head)
}

// ParseAssessRequest reads the request in a comment's body: false when it
// has none, or one with a field missing or malformed.
func ParseAssessRequest(body string) (AssessRequest, bool) {
	m := assessRequestRE.FindStringSubmatch(body)
	if m == nil {
		return AssessRequest{}, false
	}
	var a AssessRequest
	for _, f := range strings.Fields(m[1]) {
		k, v, _ := strings.Cut(f, "=")
		switch k {
		case "step":
			a.Step = v
		case "recipe":
			a.Recipe = v
		case "head":
			a.Head = v
		}
	}
	if !stepIDRE.MatchString(a.Step) || !recipeRE.MatchString(a.Recipe) || !shaRE.MatchString(a.Head) {
		return AssessRequest{}, false
	}
	return a, true
}

// IsAssessComment is whether a comment is a graph-assess keyed comment.
func IsAssessComment(body string) bool { return assessKeyRE.MatchString(body) }

// AssessRecipe is the recipe a graph asked to assess a PR with at head:
// the request in the latest graph-assess keyed comment by watcher (the
// reconciler writes as the watcher; anyone else's comment names nothing
// the runner will run), when its head is the PR's. "" for none.
func AssessRecipe(comments []*githubv39.IssueComment, watcher, head string) string {
	for i := len(comments) - 1; i >= 0; i-- {
		c := comments[i]
		if !strings.EqualFold(c.GetUser().GetLogin(), watcher) || !IsAssessComment(c.GetBody()) {
			continue
		}
		a, ok := ParseAssessRequest(c.GetBody())
		if !ok || head == "" || !strings.HasPrefix(head, a.Head) {
			return ""
		}
		return a.Recipe
	}
	return ""
}

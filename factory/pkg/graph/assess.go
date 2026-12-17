package graph

import (
	"fmt"
	"regexp"
	"slices"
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

// Grade is a step's assessment at a head, as the keyed comment records it.
type Grade struct {
	Step  string
	Head  string
	Grade string
	// From is GradeFromLabel for a grade adopted from the PR's label when
	// the graph moved to v1alpha2, "" for one an assessment it asked for
	// gave.
	From string
}

// GradeFromLabel is Grade.From for a grade adopted from a PR's label.
const GradeFromLabel = "label"

var gradeRE = regexp.MustCompile(`<!--\s*factory:graph-grade\s+([^>]*?)\s*-->`)

// Marker is the grade as the keyed comment carries it.
func (g Grade) Marker() string {
	from := ""
	if g.From != "" {
		from = " from=" + g.From
	}
	return fmt.Sprintf("<!-- factory:graph-grade step=%s head=%s grade=%s%s -->", g.Step, g.Head, g.Grade, from)
}

// AssessComment is the graph-assess keyed comment on a PR: the open
// request, if any, and the grades given its steps, one per step.
type AssessComment struct {
	Request *AssessRequest
	Grades  []Grade
}

// ParseAssessComment reads a graph-assess keyed comment's body.
func ParseAssessComment(body string) AssessComment {
	var c AssessComment
	if a, ok := ParseAssessRequest(body); ok {
		c.Request = &a
	}
	for _, m := range gradeRE.FindAllStringSubmatch(body, -1) {
		var g Grade
		for _, f := range strings.Fields(m[1]) {
			k, v, _ := strings.Cut(f, "=")
			switch k {
			case "step":
				g.Step = v
			case "head":
				g.Head = v
			case "grade":
				g.Grade = v
			case "from":
				g.From = v
			}
		}
		if stepIDRE.MatchString(g.Step) && shaRE.MatchString(g.Head) && slices.Contains(Grades, g.Grade) {
			c.Grades = append(c.Grades, g)
		}
	}
	return c
}

// GradeAt is the step's grade at head; false when it has none there (none
// recorded, or one of an earlier head).
func (c AssessComment) GradeAt(step, head string) (string, bool) {
	for _, g := range c.Grades {
		if g.Step == step && head != "" && g.Head == head {
			return g.Grade, true
		}
	}
	return "", false
}

// with is the comment with g recorded (the step's earlier grade replaced)
// and no open request.
func (c AssessComment) with(g Grade) AssessComment {
	out := AssessComment{}
	for _, old := range c.Grades {
		if old.Step != g.Step {
			out.Grades = append(out.Grades, old)
		}
	}
	out.Grades = append(out.Grades, g)
	return out
}

// Body renders the keyed comment: what is asked and what was graded, for
// people, then the markers.
func (c AssessComment) Body(v int) string {
	var b strings.Builder
	b.WriteString("**Issue graph assessments**\n\n")
	if a := c.Request; a != nil {
		fmt.Fprintf(&b, "Assessing step `%s` at %s with `%s`.\n\n", a.Step, short(a.Head), a.Recipe)
	}
	for _, g := range c.Grades {
		from := ""
		if g.From == GradeFromLabel {
			from = " (adopted from the PR's label)"
		}
		fmt.Fprintf(&b, "- step `%s`: **%s** at %s%s\n", g.Step, g.Grade, short(g.Head), from)
	}
	if len(c.Grades) > 0 {
		b.WriteString("\n")
	}
	if c.Request != nil {
		b.WriteString(c.Request.Marker() + "\n")
	}
	for _, g := range c.Grades {
		b.WriteString(g.Marker() + "\n")
	}
	fmt.Fprintf(&b, "<!-- factory:comment key=%s v=%d -->", AssessKey, v)
	return b.String()
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// AssessPR is the PR a step with assess pushed to, as observed for its
// assessment: its head, whether it is a draft, its labels, and its
// graph-assess keyed comment (the watcher's; CommentID 0 for none yet).
type AssessPR struct {
	Number    int
	Author    string
	Head      string
	Draft     bool
	Labels    []string
	CommentID int64
	Comment   AssessComment
}

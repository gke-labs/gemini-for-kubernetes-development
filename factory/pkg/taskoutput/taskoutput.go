// Package taskoutput is the one shape every task's result takes: a typed
// document naming what it is about (target), where it came from (source)
// and the result itself (spec). A task leaves it in its task directory as
// File; `factory sandbox task output` prints it and `factory apply` acts
// on it — the task stays read-only and whoever applies the result does so
// with their own token, after a human has looked at it if they want one
// to.
package taskoutput

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/tasks"
)

const (
	// File is the task-directory file a task's result is in.
	File = "task-output.yaml"
	// AppliedFile marks, in a task directory, that the task's result was
	// applied: `factory recipe --apply` run again does not pick it up.
	AppliedFile = "task-output.applied"
	// ApplyFailedFile marks, in a task directory, that applying the task's
	// result failed, and why (ApplyFailure): the task itself succeeded, its
	// apply did not. A later apply that succeeds empties it, so an empty
	// or missing file is no failure.
	ApplyFailedFile = "task-output.apply-failed"
	// FrameFile is a task's result without the result: what it is about,
	// where it came from and what can be done with it. File is the result
	// file wrapped in it, again whenever the agent writes the file after
	// the task (Refresh), in a later turn of the conversation.
	FrameFile  = "task-output.frame.yaml"
	APIVersion = "factory.gemini.google.com/v1alpha1"
)

// Decl declares a task's result: which kind it is, the task-directory
// file the agent wrote it to, what can be done with it (none: its kind's
// defaults), and the spec field a glance at it shows (Preview). An
// Optional result a task may leave or not: an agent chore that changed
// nothing has nothing to open.
type Decl struct {
	Kind     string   `yaml:"kind" json:"kind"`
	From     string   `yaml:"from" json:"from"`
	Optional bool     `yaml:"optional,omitempty" json:"optional,omitempty"`
	Actions  []Action `yaml:"actions,omitempty" json:"actions,omitempty"`
	Preview  string   `yaml:"preview,omitempty" json:"preview,omitempty"`
	// Comment says how the comment action writes the result.
	Comment *CommentOptions `yaml:"comment,omitempty" json:"comment,omitempty"`
	// OnFinish is the one action whoever runs the recipe for a board
	// applies when the run ends (fix's open-pr, review's post-review): an
	// apply action the result offers. Unset, the result waits for a
	// click. The CLI applies nothing unless asked (--apply), and the
	// overseer says what it applies itself.
	OnFinish string `yaml:"on-finish,omitempty" json:"onFinish,omitempty"`
}

// PreviewRE is what a preview names: a text field of the spec, such as
// spec.assessment.
var PreviewRE = regexp.MustCompile(`^spec(\.[A-Za-z][A-Za-z0-9_]*)+$`)

// Document is one result.
type Document struct {
	APIVersion string    `yaml:"apiVersion" json:"apiVersion"`
	Kind       string    `yaml:"kind" json:"kind"`
	Target     Target    `yaml:"target" json:"target"`
	Source     Source    `yaml:"source,omitempty" json:"source,omitempty"`
	Spec       yaml.Node `yaml:"spec" json:"-"`
	// Actions are what can be done with the result (Offered).
	Actions []Action `yaml:"actions,omitempty" json:"actions,omitempty"`
	// Preview is the spec field whoever lists the result shows of it, a
	// line or two, as its recipe declared it; unset, its edit action's
	// field when that is markdown.
	Preview string `yaml:"preview,omitempty" json:"preview,omitempty"`
	// Comment is its recipe's Decl.Comment.
	Comment *CommentOptions `yaml:"comment,omitempty" json:"comment,omitempty"`
	// Attachments are the files Comment.Attach names, as they were when
	// the result was wrapped.
	Attachments []Attachment `yaml:"attachments,omitempty" json:"attachments,omitempty"`
}

// CommentOptions say how the comment action writes a result. With a Key,
// the item has one comment of that key: the first apply posts it, every
// later one - another task's result - edits it, numbering the versions
// (KeyedComment).
type CommentOptions struct {
	Key string `yaml:"key,omitempty" json:"key,omitempty"`
	// Prefix is a line the comment starts with, above its heading: a
	// directive such as /overseer-ignore, so the overseer does not act on
	// the comment as on a request.
	Prefix string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	// Heading replaces the kind's heading line (**Triage assessment**,
	// **Implementation plan**, **Summary**); "" leaves the heading out.
	// Unset, the kind's.
	Heading *string `yaml:"heading,omitempty" json:"heading,omitempty"`
	// Attach names task files whose content the comment carries, each
	// verbatim in a collapsed block after the result - evidence a step
	// produced (a capture a script wrote), not the agent's words. They are
	// read into the result when it is wrapped (Attachments), so apply has
	// them wherever it runs. A file the task did not write is left out.
	// A Change carries them too: open-pr puts them in the body of the PR
	// it opens, or in the comment on the issue when nothing changed.
	Attach []string `yaml:"attach,omitempty" json:"attach,omitempty"`
}

// Attachment is a task file a recipe attaches to its comment
// (CommentOptions.Attach), read when the result is wrapped: its content -
// at most MaxAttachment bytes of it - and the size and sha256 of the whole
// file, so whoever reads the comment can match it against the task's
// archived copy.
type Attachment struct {
	Name    string `yaml:"name" json:"name"`
	Size    int    `yaml:"size" json:"size"`
	SHA256  string `yaml:"sha256" json:"sha256"`
	Content string `yaml:"content" json:"content"`
}

// MaxAttachment is the most of an attached file a result carries: a
// comment holds at most CommentLimit characters, all attachments and the
// result together.
const MaxAttachment = 60000

// ReadAttachments reads c's attached files from taskDir. A file that is
// not there, or not a plain file name, is left out.
func ReadAttachments(taskDir string, c *CommentOptions) []Attachment {
	if c == nil {
		return nil
	}
	var out []Attachment
	for _, name := range c.Attach {
		if !AttachName(name) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(taskDir, name))
		if err != nil {
			continue
		}
		out = append(out, NewAttachment(name, data))
	}
	return out
}

// NewAttachment is the attachment of a file named name holding data.
func NewAttachment(name string, data []byte) Attachment {
	sum := sha256.Sum256(data)
	content := string(data)
	if len(content) > MaxAttachment {
		content = cutAtLine(content, MaxAttachment)
	}
	return Attachment{Name: name, Size: len(data), SHA256: hex.EncodeToString(sum[:]), Content: content}
}

// AttachName reports whether name may be attached: a plain file name of
// the task directory.
func AttachName(name string) bool {
	return name != "" && name == filepath.Base(name) && !strings.HasPrefix(name, ".")
}

// cutAtLine is the longest prefix of s, at most n bytes, that ends at a
// line end (or at n when the first line is longer), never in a UTF-8
// sequence.
func cutAtLine(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[:n]
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		return cut[:i+1]
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// heading is the heading line a comment of a kind whose own is def
// starts with: c's when it sets one ("" for none).
func (c *CommentOptions) heading(def string) string {
	if c != nil && c.Heading != nil {
		return strings.TrimSpace(*c.Heading)
	}
	return def
}

// withPrefix puts c's prefix line above body.
func (c *CommentOptions) withPrefix(body string) string {
	if c == nil || strings.TrimSpace(c.Prefix) == "" {
		return body
	}
	return strings.TrimSpace(c.Prefix) + "\n\n" + body
}

// ValidateComment checks a recipe's comment options.
func ValidateComment(c *CommentOptions) error {
	if c == nil {
		return nil
	}
	if c.Key != "" && !CommentKeyRE.MatchString(c.Key) {
		return fmt.Errorf("comment key %q is not lowercase letters, digits and dashes, starting with a letter", c.Key)
	}
	if strings.Contains(strings.TrimSpace(c.Prefix), "\n") {
		return fmt.Errorf("comment prefix must be one line")
	}
	if c.Heading != nil && strings.Contains(strings.TrimSpace(*c.Heading), "\n") {
		return fmt.Errorf("comment heading must be one line")
	}
	return nil
}

// withHeading is body under heading, or body alone when heading is "".
func withHeading(heading, body string) string {
	if heading == "" {
		return body
	}
	return heading + "\n\n" + body
}

// CommentKeyRE is what a comment key may be.
var CommentKeyRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// Target is the issue, PR or repository the result is about.
type Target struct {
	URL string `yaml:"url" json:"url"`
	// Commit is the commit a PR's result is of: the head a Review
	// reviewed, which its comments are placed on, or the head a Change
	// pushed.
	Commit string `yaml:"commit,omitempty" json:"commit,omitempty"`
}

// Source is the task that produced the result. Task also marks what apply
// writes, so applying a result twice does not write it twice.
type Source struct {
	Sandbox string `yaml:"sandbox,omitempty" json:"sandbox,omitempty"`
	Task    string `yaml:"task,omitempty" json:"task,omitempty"`
	// Session is the task whose conversation the task continued, the one
	// to continue; unset, it is Task's own.
	Session string `yaml:"session,omitempty" json:"session,omitempty"`
	Recipe  string `yaml:"recipe,omitempty" json:"recipe,omitempty"`
	Engine  string `yaml:"engine,omitempty" json:"engine,omitempty"`
}

// kind is what taskoutput knows of one kind of result.
type kind struct {
	// parse turns what the agent wrote into the spec, failing on anything
	// apply could not act on.
	parse func(raw string) (any, error)
}

var kinds = map[string]kind{
	"Triage":  {parse: parseTriage},
	"Plan":    {parse: parsePlan},
	"Notes":   {parse: parseNotes},
	"Review":  {parse: parseReview},
	"Change":  {parse: parseChange},
	"Summary": {parse: parseSummary},
	"FanOut":  {parse: parseFanOut},
	"Issues":  {parse: parseIssues},
}

// Known reports whether kind is one taskoutput can wrap and apply.
func Known(k string) bool {
	_, ok := kinds[k]
	return ok
}

// KnownKinds lists them, for error messages.
func KnownKinds() []string {
	var out []string
	for k := range kinds {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Wrap makes the document for what an agent wrote, as kind k.
func Wrap(k, raw string, target Target, source Source) (*Document, error) {
	kd, ok := kinds[k]
	if !ok {
		return nil, fmt.Errorf("unknown task output kind %q (known: %s)", k, strings.Join(KnownKinds(), ", "))
	}
	spec, err := kd.parse(utf8JSON(raw))
	if err != nil {
		return nil, fmt.Errorf("%s output: %w", k, err)
	}
	doc := &Document{APIVersion: APIVersion, Kind: k, Target: target, Source: source}
	if err := doc.Spec.Encode(spec); err != nil {
		return nil, err
	}
	return doc, nil
}

// utf8JSON is raw as YAML can read it: an output written as JSON (a
// recipe's step json.dump-ing it: JSON is YAML) re-encoded by Go, which
// writes a character outside the Basic Multilingual Plane as UTF-8, where
// Python's json escapes it as a surrogate pair (\ud83d\udc40) - a YAML
// parser refuses those ("invalid Unicode character escape code"). Anything
// else is left as it is.
func utf8JSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") || !json.Valid([]byte(trimmed)) {
		return raw
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return raw
	}
	return buf.String()
}

// Marshal writes documents as a YAML stream.
func Marshal(docs ...*Document) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	for _, d := range docs {
		if err := enc.Encode(d); err != nil {
			return nil, err
		}
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Parse reads a YAML stream of documents and checks each is one this
// version of factory understands.
func Parse(data []byte) ([]*Document, error) {
	var docs []*Document
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var d Document
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parsing task output: %w", err)
		}
		if d.APIVersion != APIVersion {
			return nil, fmt.Errorf("task output apiVersion %q: want %s", d.APIVersion, APIVersion)
		}
		if !Known(d.Kind) {
			return nil, fmt.Errorf("unknown task output kind %q (known: %s)", d.Kind, strings.Join(KnownKinds(), ", "))
		}
		if d.Target.URL == "" {
			return nil, fmt.Errorf("%s task output has no target.url", d.Kind)
		}
		docs = append(docs, &d)
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("no task output documents")
	}
	return docs, nil
}

// Triage is a Triage document's spec.
type Triage = tasks.TriageSuggestion

// Text is the result as another recipe's input takes it: its spec's
// markdown when it has one, else its spec as YAML.
func (d *Document) Text() (string, error) {
	var md struct {
		Markdown string `yaml:"markdown"`
	}
	if err := d.Spec.Decode(&md); err == nil && strings.TrimSpace(md.Markdown) != "" {
		return strings.TrimSpace(md.Markdown) + "\n", nil
	}
	out, err := yaml.Marshal(&d.Spec)
	if err != nil {
		return "", fmt.Errorf("%s spec: %w", d.Kind, err)
	}
	return string(out), nil
}

// TriageSpec decodes a Triage document's spec.
func (d *Document) TriageSpec() (*Triage, error) {
	if d.Kind != "Triage" {
		return nil, fmt.Errorf("%s task output is not a Triage", d.Kind)
	}
	var t Triage
	if err := d.Spec.Decode(&t); err != nil {
		return nil, fmt.Errorf("Triage spec: %w", err)
	}
	return &t, validateTriage(&t)
}

func parseTriage(raw string) (any, error) {
	var out tasks.TriageAgentOutput
	if err := yaml.Unmarshal([]byte(CleanAgentYAML(raw, "triage:")), &out); err != nil {
		return nil, err
	}
	if out.Triage == nil {
		return nil, fmt.Errorf("no triage: block")
	}
	t := out.Triage
	t.Outcome, t.Close = strings.TrimSpace(t.Outcome), strings.TrimSpace(t.Close)
	if err := validateTriage(t); err != nil {
		return nil, err
	}
	return t, nil
}

// Plan is a Plan document's spec: an implementation plan for an issue,
// in markdown, which a fix can follow (fix.yaml's input from: Plan).
type Plan struct {
	Markdown string `yaml:"markdown"`
}

// PlanSpec decodes a Plan document's spec.
func (d *Document) PlanSpec() (*Plan, error) {
	if d.Kind != "Plan" {
		return nil, fmt.Errorf("%s task output is not a Plan", d.Kind)
	}
	var p Plan
	if err := d.Spec.Decode(&p); err != nil {
		return nil, fmt.Errorf("Plan spec: %w", err)
	}
	if strings.TrimSpace(p.Markdown) == "" {
		return nil, fmt.Errorf("Plan spec has no markdown")
	}
	return &p, nil
}

func parsePlan(raw string) (any, error) {
	md := CleanAgentMarkdown(raw)
	if md == "" {
		return nil, fmt.Errorf("the plan is empty")
	}
	return &Plan{Markdown: md}, nil
}

// CleanAgentMarkdown is the markdown in an agent's reply, without a fence
// around all of it.
func CleanAgentMarkdown(raw string) string {
	s := strings.TrimSpace(raw)
	for _, open := range []string{"```markdown\n", "```md\n", "```\n"} {
		if strings.HasPrefix(s, open) && strings.HasSuffix(s, "```") {
			s = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, open), "```"))
			break
		}
	}
	return s
}

// CleanAgentYAML is the YAML in an agent's reply: without anything said
// before the line that starts with indicator, and without the markdown
// fence around it. A closing fence goes only with an opening one before the
// YAML (at the start, or after what was said): a reply that is plain YAML
// may end in a fence of its own, inside a block scalar (a PR body's
// ```release-note block), and that is kept.
func CleanAgentYAML(raw, indicator string) string {
	s := strings.TrimSpace(raw)
	start := 0
	if indicator != "" && !strings.HasPrefix(s, indicator) {
		if i := strings.Index(s, "\n"+indicator); i != -1 {
			start = i + 1
		}
	}
	before := s[:start]
	if start == 0 {
		// No indicator found after something said: the fence, if any, is
		// the reply's first line.
		if line, rest, ok := strings.Cut(s, "\n"); ok && isOpeningFence(line) {
			before, s = line, rest
		}
	} else {
		s = s[start:]
	}
	fenced := false
	for _, line := range strings.Split(before, "\n") {
		if isOpeningFence(line) {
			fenced = true
		}
	}
	if fenced {
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	return strings.TrimSpace(s)
}

// isOpeningFence reports whether line opens a markdown fence for YAML, or
// for anything.
func isOpeningFence(line string) bool {
	switch strings.TrimSpace(line) {
	case "```yaml", "```yml", "```":
		return true
	}
	return false
}

// WriteFrame leaves doc, whose spec is not read, as the frame Refresh
// wraps the result file in.
func WriteFrame(taskDir string, doc *Document) error {
	frame := *doc
	frame.Spec = yaml.Node{}
	out, err := Marshal(&frame)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(taskDir, FrameFile), out, 0o644)
}

// Refresh wraps the result file, from, in the task's frame into File,
// when the agent wrote the file since File was wrapped (or File is not
// there yet): a result rewritten in a later turn is read as rewritten. False
// with no error when there is nothing to do: no frame, no result, or
// File as new. A result that does not parse leaves File as it was.
func Refresh(taskDir, from string) (bool, error) {
	result, err := os.Stat(filepath.Join(taskDir, from))
	if err != nil || result.Size() == 0 {
		return false, nil
	}
	// File carries the result's time once it wraps it: any other time is
	// a result written since.
	if out, err := os.Stat(filepath.Join(taskDir, File)); err == nil && out.ModTime().Equal(result.ModTime()) {
		return false, nil
	}
	data, err := os.ReadFile(filepath.Join(taskDir, FrameFile))
	if err != nil {
		return false, nil // a task older than frames, or a Change, which is not rewrapped
	}
	var frame Document
	if err := yaml.Unmarshal(data, &frame); err != nil {
		return false, fmt.Errorf("reading %s: %w", FrameFile, err)
	}
	raw, err := os.ReadFile(filepath.Join(taskDir, from))
	if err != nil {
		return false, err
	}
	doc, err := Wrap(frame.Kind, string(raw), frame.Target, frame.Source)
	if err != nil {
		return false, err
	}
	doc.Actions, doc.Preview, doc.Comment = frame.Actions, frame.Preview, frame.Comment
	doc.Attachments = ReadAttachments(taskDir, frame.Comment)
	out, err := Marshal(doc)
	if err != nil {
		return false, err
	}
	path := filepath.Join(taskDir, File)
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return false, err
	}
	return true, os.Chtimes(path, result.ModTime(), result.ModTime())
}

// ApplyFailure is what ApplyFailedFile says: the action applied (empty for
// all of the result's writes), when, and the error.
type ApplyFailure struct {
	Action string    `json:"action,omitempty"`
	At     time.Time `json:"at"`
	Error  string    `json:"error"`
}

// ParseApplyFailure reads ApplyFailedFile's content: nil when it is empty
// (a later apply succeeded) or not one.
func ParseApplyFailure(data []byte) *ApplyFailure {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var f ApplyFailure
	if err := json.Unmarshal(data, &f); err != nil || f.Error == "" {
		return nil
	}
	return &f
}

package graph

import (
	"fmt"
	"strings"
)

// statusMarker marks the watcher's status comment on a parent.
var statusMarker = fmt.Sprintf("<!-- factory:comment key=%s v=1 -->", StatusKey)

// IsStatusComment is whether body is a graph status comment.
func IsStatusComment(body string) bool { return strings.Contains(body, statusMarker) }

// NotStartedStatus is the status comment of an issue labelled to start a
// graph (<trigger>/graph) that has no factory-graph block saying which: it
// names what the block needs, so a person can add it. The next pass after
// they do replaces it with the graph's status.
func NotStartedStatus(trigger string) string {
	if trigger == "" {
		trigger = "overseer"
	}
	return fmt.Sprintf("### Issue graph - Not started · no `factory-graph` block\n\n"+
		"This issue is labelled `%s/graph`, but its description has no `factory-graph` block, so no graph runs. "+
		"Add one naming the graph and its parameters, for example:\n\n"+
		"````markdown\n```factory-graph\ngraph: <graph name, a file in .agents/graphs>\nparams:\n  <param>: \"<value>\"\n```\n````\n\n"+
		"or take the label off.\n\n%s", trigger, statusMarker)
}

// RenderStatus is the parent's status comment: the phase, a row per step,
// and the state block. It has no timestamps of its own, so it changes only
// when something real does.
func RenderStatus(source string, version int, s *Spec, r Result) string {
	var b strings.Builder
	finished := 0
	for _, st := range r.Steps {
		if done(st.State) {
			finished++
		}
	}
	fmt.Fprintf(&b, "### Issue graph - %s · %d/%d done", r.Phase, finished, len(r.Steps))
	if r.Reason != "" {
		fmt.Fprintf(&b, " · %s", r.Reason)
	}
	b.WriteString("\n\n")
	if s != nil && len(r.Steps) > 0 {
		b.WriteString(renderDiagram(s, r))
		b.WriteString("\n<details><summary>Steps</summary>\n\n")
		b.WriteString("| Step | After | Then | Issue | State |\n|---|---|---|---|---|\n")
		for _, st := range r.Steps {
			step := s.Step(st.ID)
			after, then := "-", ThenFix
			if step != nil {
				then = step.ThenOrDefault()
				if len(step.After) > 0 {
					after = strings.Join(step.After, ", ")
				}
			}
			if st.ID == FinallyID {
				after = "every step"
			}
			issue := "-"
			if st.Child > 0 {
				issue = fmt.Sprintf("#%d", st.Child)
			}
			state := stateIcon(st.State)
			if st.Before != "" {
				state = "✅ Done before the graph (" + st.Before + ")"
			}
			if st.Waiting != "" {
				state += " · waiting: " + st.Waiting
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", st.ID, after, then, issue, state)
		}
		b.WriteString("\n</details>\n\n")
	}
	if s != nil {
		b.WriteString(renderAssessments(s, r))
	}
	if len(r.MissingLabels) > 0 {
		var names []string
		for _, l := range r.MissingLabels {
			names = append(names, "`"+l+"`")
		}
		fmt.Fprintf(&b, "> ⚠️ Labels this graph uses do not exist in the repository, and the watcher may not create them: %s. Steps go without them until someone with triage access creates them.\n\n", strings.Join(names, ", "))
	}
	if len(r.Orphans) > 0 {
		var refs []string
		for _, n := range r.Orphans {
			refs = append(refs, fmt.Sprintf("#%d", n))
		}
		fmt.Fprintf(&b, "> Orphaned (their steps are no longer in the definition): %s\n\n", strings.Join(refs, ", "))
	}
	steps := "steps: " + source
	if source == SourcePlan && version > 0 {
		steps = fmt.Sprintf("steps: plan v%d", version)
	}
	if s != nil {
		steps += fmt.Sprintf(" · maxActive %d", s.ActiveLimit())
	}
	fmt.Fprintf(&b, "<sub>%s</sub>\n\n%s\n%s", steps, r.State.Block(), statusMarker)
	return b.String()
}

// renderDiagram is the graph as a mermaid flowchart, which GitHub draws in
// a comment: a node per step - green when done, blue when active, yellow
// when its work is in its group's PR, dashed grey when not started - with
// its issue, the after edges between them, and, for a grouped graph, a box
// around each group's steps: one PR. Nodes link to their issues
// (Result.IssuesURL), opening a new tab.
func renderDiagram(s *Spec, r Result) string {
	node := map[string]string{}
	state := map[string]StepStatus{}
	for i, st := range r.Steps {
		node[st.ID] = fmt.Sprintf("n%d", i)
		state[st.ID] = st
	}
	var b strings.Builder
	b.WriteString("```mermaid\nflowchart LR\n")
	define := func(id, indent string) {
		st := state[id]
		label := diagramIcon(st.State) + id
		var notes []string
		if st.Child > 0 {
			notes = append(notes, fmt.Sprintf("#%d", st.Child))
		}
		if st.Before != "" {
			notes = append(notes, "done before: "+st.Before)
		}
		switch st.State {
		case StepActive:
			notes = append(notes, "active")
		case StepInGroup:
			notes = append(notes, "in the PR")
		case StepSkipped:
			notes = append(notes, "skipped")
		case StepReady:
			notes = append(notes, "ready")
		}
		if step := s.Step(id); step != nil && step.GroupGate && r.Grouped {
			notes = append(notes, "gate")
		}
		if len(notes) > 0 {
			label += "<br/><small>" + strings.Join(notes, " · ") + "</small>"
		}
		open, closing := "[\"", "\"]"
		if id == FinallyID {
			open, closing = "([\"", "\"])" // rounded: the closing step
		}
		fmt.Fprintf(&b, "%s%s%s%s%s:::%s\n", indent, node[id], open, label, closing, diagramClass(st.State))
	}
	defined := map[string]bool{}
	if r.Grouped {
		g := 0
		for _, st := range s.Steps {
			if s.GroupPrev(st.ID) != "" || s.GroupNext(st.ID) == "" {
				continue // not the first of a group of two or more
			}
			var members []string
			for id := st.ID; id != ""; id = s.GroupNext(id) {
				members = append(members, id)
			}
			title, merged, pr := "one PR", true, 0
			for _, id := range members {
				merged = merged && state[id].State == StepSucceeded
				if state[id].PR > 0 {
					pr = state[id].PR
				}
			}
			if pr > 0 {
				title = fmt.Sprintf("PR #%d", pr)
			}
			if merged {
				title += " · merged"
			}
			fmt.Fprintf(&b, "  subgraph g%d[\"%s\"]\n    direction LR\n", g, title)
			for _, id := range members {
				define(id, "    ")
				defined[id] = true
			}
			b.WriteString("  end\n")
			cls := "pr"
			if merged {
				cls = "prmerged"
			}
			fmt.Fprintf(&b, "  class g%d %s\n", g, cls)
			g++
		}
	}
	for _, st := range r.Steps {
		if !defined[st.ID] {
			define(st.ID, "  ")
		}
	}
	// The after edges; finally follows the steps no other step follows.
	followed := map[string]bool{}
	for _, st := range s.Steps {
		for _, a := range st.After {
			if node[a] != "" && node[st.ID] != "" {
				fmt.Fprintf(&b, "  %s --> %s\n", node[a], node[st.ID])
				followed[a] = true
			}
		}
	}
	if s.Finally != nil && node[FinallyID] != "" {
		for _, st := range s.Steps {
			if !followed[st.ID] {
				fmt.Fprintf(&b, "  %s --> %s\n", node[st.ID], node[FinallyID])
			}
		}
	}
	// Absolute, in a new tab: GitHub draws the diagram in a frame of its
	// own (viewscreen.githubusercontent.com), where a relative link
	// resolves against the frame, not the issue.
	for _, st := range r.Steps {
		if st.Child > 0 && r.IssuesURL != "" {
			fmt.Fprintf(&b, "  click %s \"%s%d\" _blank\n", node[st.ID], r.IssuesURL, st.Child)
		}
	}
	b.WriteString(`  classDef done fill:#dafbe1,stroke:#1a7f37,color:#116329,stroke-width:2px
  classDef active fill:#ddf4ff,stroke:#0969da,color:#0550ae,stroke-width:3px
  classDef ingroup fill:#fff8c5,stroke:#9a6700,color:#7d4e00,stroke-width:2px
  classDef ready fill:#f6f8fa,stroke:#0969da,color:#0550ae,stroke-dasharray:4 3
  classDef pending fill:#f6f8fa,stroke:#8c959f,color:#59636e,stroke-dasharray:4 3
  classDef skipped fill:#f6f8fa,stroke:#8c959f,color:#8c959f
  classDef pr fill:#fffdf0,stroke:#9a6700,stroke-dasharray:3 3
  classDef prmerged fill:#f6fff8,stroke:#1a7f37
`)
	b.WriteString("```\n")
	return b.String()
}

func diagramIcon(state string) string {
	switch state {
	case StepSucceeded:
		return "✓ "
	case StepSkipped:
		return "⏭ "
	case StepActive:
		return "● "
	case StepInGroup:
		return "📦 "
	}
	return ""
}

func diagramClass(state string) string {
	switch state {
	case StepSucceeded:
		return "done"
	case StepSkipped:
		return "skipped"
	case StepActive:
		return "active"
	case StepInGroup:
		return "ingroup"
	case StepReady:
		return "ready"
	}
	return "pending"
}

func stateIcon(state string) string {
	switch state {
	case StepSucceeded:
		return "✅ Succeeded"
	case StepSkipped:
		return "⏭️ Skipped"
	case StepActive:
		return "🔄 Active"
	case StepInGroup:
		return "📦 In the group's PR"
	case StepReady:
		return "▶️ Ready"
	}
	return "⏳ Pending"
}

// renderAssessments is the status's Assessments section, for a v1alpha2
// graph with assess: a row per assessed step - its PR, its grade there
// (or where its assessment is), and what the grade does: gate the next
// step, or, on a PR's last step, be the merge grade. Nothing when no step
// has assess.
func renderAssessments(s *Spec, r Result) string {
	var rows []string
	for _, ss := range r.Steps {
		st := s.Step(ss.ID)
		if st == nil || st.Assess == nil {
			continue
		}
		role := "gates " + s.GroupNext(ss.ID)
		if s.GroupNext(ss.ID) == "" {
			role = "merge grade"
		}
		role += " · passes on " + strings.Join(st.Assess.PassGrades(), ", ")
		pr, grade, result := "-", "not yet", ""
		if a := ss.Assess; a != nil {
			pr = fmt.Sprintf("#%d", a.PR)
			switch {
			case a.Grade != "" && a.AtHead:
				grade = "**" + a.Grade + "**"
				result = "✅ passes"
				if !a.Passes {
					result = "❌ fails"
				}
			case a.Running:
				grade = "⏳ assessing"
			case a.Asked:
				grade = "⏳ asked"
			case a.Grade != "":
				grade = fmt.Sprintf("~~%s~~ at %s (pushed since)", a.Grade, short(a.Head))
			}
			switch {
			case a.OverrideBy != "":
				result = strings.TrimSpace(result + " · overridden by @" + a.OverrideBy)
			case a.OverrideIgnored != "":
				result = strings.TrimSpace(result + " · override by @" + a.OverrideIgnored + " ignored (a bot)")
			}
		} else if ss.State == StepSucceeded {
			grade = "done"
		}
		if result != "" {
			role = result + " · " + role
		}
		rows = append(rows, fmt.Sprintf("| %s | %s | %s | %s |", ss.ID, pr, grade, role))
	}
	if len(rows) == 0 {
		return ""
	}
	return "#### Assessments\n\n| Step | PR | Grade | |\n|---|---|---|---|\n" + strings.Join(rows, "\n") + "\n\n"
}

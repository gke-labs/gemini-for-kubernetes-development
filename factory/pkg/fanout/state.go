package fanout

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
)

// ProgressMarker marks the comment the fan-out keeps its progress in.
const ProgressMarker = "<!-- factory:fanout-progress -->"

var stateRe = regexp.MustCompile(`<!--\s*factory:fanout-state\s+(\{.*?\})\s*-->`)

// State is what a fan-out remembers between passes, kept in a hidden block
// of the progress comment so that GitHub holds all of it.
type State struct {
	// Window is how many children may be labelled and open at once.
	Window int `json:"window"`
	// Group is how many items the next child is made with.
	Group int `json:"group"`
	// Counted are the children closed and the PRs closed unmerged that the
	// window has already moved for, so a pass never counts one twice.
	Counted []int `json:"counted,omitempty"`
	// Checkpoints are the checkpoints already stopped at.
	Checkpoints []int `json:"checkpoints,omitempty"`
	// Children are the item children created, by item key: a child made
	// for a group of items is there once per item. GitHub's search
	// and timeline can lag a creation; this cannot.
	Children map[string]int `json:"children,omitempty"`
	// Final is the final child, once created.
	Final int `json:"final,omitempty"`
	// Started are the children the fan-out labelled. One is never labelled
	// again, so a person who unlabels a child has the last word.
	Started []int `json:"started,omitempty"`
	// Outcomes are closed children's PR outcomes, by child number: what a
	// pass would read from the child's timeline, kept so that it is not read
	// again. A timeline is the costly read - every cross-reference on it
	// embeds the repository, whose push time and open issue count change
	// with every push and issue, so GitHub never answers it 304 - and a
	// closed child's outcome no longer changes. A child is recorded once
	// none of its PRs is open and it has a merged PR or was closed a pass
	// ago (recordOutcomes); a reopened child's outcome goes.
	Outcomes map[int]Outcome `json:"outcomes,omitempty"`
}

// Outcome is a closed child's PR outcome: the PR its progress row shows
// (mainPR), and whether it merged; PR 0 for a child with none.
type Outcome struct {
	PR     int  `json:"pr,omitempty"`
	Merged bool `json:"merged,omitempty"`
}

// ParseState reads the state block from a progress comment.
func ParseState(body string) (*State, bool) {
	m := stateRe.FindStringSubmatch(body)
	if m == nil {
		return nil, false
	}
	var st State
	if err := json.Unmarshal([]byte(m[1]), &st); err != nil || st.Window < 1 || st.Group < 1 {
		return nil, false
	}
	return &st, true
}

// block renders the state block.
func (st State) block() string {
	data, _ := json.Marshal(st)
	return fmt.Sprintf("<!-- factory:fanout-state %s -->", data)
}

// Created records a child the caller created for c, as number.
func (st *State) Created(c NewChild, number int) {
	if c.Final {
		st.Final = number
	} else {
		if st.Children == nil {
			st.Children = map[string]int{}
		}
		for _, k := range c.Keys {
			st.Children[k] = number
		}
	}
	if len(c.Labels) > 0 {
		st.started(number)
	}
}

func (st *State) counted(n int) bool { return slices.Contains(st.Counted, n) }

func (st *State) count(n int) {
	if !st.counted(n) {
		st.Counted = append(st.Counted, n)
	}
}

func (st *State) started(n int) {
	if !slices.Contains(st.Started, n) {
		st.Started = append(st.Started, n)
	}
}

func (st *State) clone() State {
	c := *st
	c.Counted = slices.Clone(st.Counted)
	c.Checkpoints = slices.Clone(st.Checkpoints)
	c.Started = slices.Clone(st.Started)
	c.Children = make(map[string]int, len(st.Children))
	for k, v := range st.Children {
		c.Children[k] = v
	}
	if st.Outcomes != nil {
		c.Outcomes = make(map[int]Outcome, len(st.Outcomes))
		for k, v := range st.Outcomes {
			c.Outcomes[k] = v
		}
	}
	return c
}

// recordOutcomes sets st's outcomes from this pass's children: a closed
// child keeps the outcome prev has for it, or gets one once none of its PRs
// is open and it has a merged PR or prev already counted it closed - a
// child closed without a merged PR is read once more, in case its PR was
// not on its timeline yet. Open children, and children this pass did not
// list, have none.
func (st *State) recordOutcomes(prev *State, children []Child) {
	out := map[int]Outcome{}
	for _, c := range children {
		if c.Open {
			continue
		}
		if prev != nil {
			if o, ok := prev.Outcomes[c.Number]; ok {
				out[c.Number] = o
				continue
			}
		}
		if slices.ContainsFunc(c.PRs, func(pr PR) bool { return pr.Open }) {
			continue
		}
		merged := slices.ContainsFunc(c.PRs, func(pr PR) bool { return pr.Merged })
		if !merged && (prev == nil || !prev.counted(c.Number)) {
			continue
		}
		var o Outcome
		if pr := mainPR(c); pr != nil {
			o = Outcome{PR: pr.Number, Merged: pr.Merged}
		}
		out[c.Number] = o
	}
	st.Outcomes = nil
	if len(out) > 0 {
		st.Outcomes = out
	}
}

// outcome is the outcome st has for c, a closed child; none for an open
// one, or with no state.
func (st *State) outcome(c *Child) (Outcome, bool) {
	if st == nil || c.Open {
		return Outcome{}, false
	}
	o, ok := st.Outcomes[c.Number]
	return o, ok
}

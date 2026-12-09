package rules

import "testing"

func TestIsBotAuthor(t *testing.T) {
	env := Env{Watcher: "argus-watcher-bot", Pool: []string{"lovelace-coder"}}
	for login, want := range map[string]bool{
		"argus-watcher-bot": true, // the watcher
		"Lovelace-Coder":    true, // the pool's, in any case
		"renovate[bot]":     true, // a GitHub App
		"feynman-agent-bot": true, // named like a bot
		"reviewbot-robot":   true,
		"maqiuyujoyce":      false, // a person
		"robotics-fan":      false, // -robot only as a suffix
		"abbot":             false, // -bot, not bot
		"":                  false,
	} {
		if got := IsBotAuthor(login, env); got != want {
			t.Errorf("IsBotAuthor(%q) = %v, want %v", login, got, want)
		}
	}
}

// opened-by: human holds for a person's issue and not a bot's; opened-by:
// bot the other way round; an organization member that is a bot is a bot.
func TestOpenedByBotOrHuman(t *testing.T) {
	env := Env{Watcher: "argus-watcher-bot", Pool: []string{"lovelace-coder"}}
	for _, tc := range []struct {
		author, assoc string
		human         bool
	}{
		{"maqiuyujoyce", "MEMBER", true},
		{"someone", "NONE", true},
		{"feynman-agent-bot", "MEMBER", false},
		{"renovate[bot]", "NONE", false},
		{"lovelace-coder", "NONE", false},
		{"argus-watcher-bot", "NONE", false},
	} {
		it := Item{Kind: OnIssue, Author: tc.author, AuthorAssociation: tc.assoc}
		if got := (When{OpenedBy: OpenedByHuman}).holds(&Rule{On: OnIssue}, it, env, nil); got != tc.human {
			t.Errorf("opened-by: human on %s's issue = %v, want %v", tc.author, got, tc.human)
		}
		if got := (When{OpenedBy: OpenedByBot}).holds(&Rule{On: OnIssue}, it, env, nil); got == tc.human {
			t.Errorf("opened-by: bot on %s's issue = %v, want %v", tc.author, got, !tc.human)
		}
	}
}

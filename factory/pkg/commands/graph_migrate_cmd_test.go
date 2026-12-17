package commands

import (
	"strings"
	"testing"
)

func TestMigrateTargets(t *testing.T) {
	const u = "https://github.com/o/r/issues/"
	owner, name, ns, err := migrateTargets("", []string{u + "1", u + "2"})
	if err != nil || owner != "o" || name != "r" || len(ns) != 2 || ns[1] != 2 {
		t.Errorf("urls: %s/%s %v %v", owner, name, ns, err)
	}
	if owner, name, ns, err = migrateTargets("o/r", nil); err != nil || owner != "o" || name != "r" || len(ns) != 0 {
		t.Errorf("repo: %s/%s %v %v", owner, name, ns, err)
	}
	for _, tc := range []struct {
		repo string
		urls []string
		want string
	}{
		{"", nil, "give --repo"},
		{"o", nil, "not owner/name"},
		{"o/r", []string{"https://github.com/x/y/issues/1"}, "is not in o/r"},
		{"", []string{"https://github.com/o/r/pull/3"}, "pull request"},
	} {
		if _, _, _, err := migrateTargets(tc.repo, tc.urls); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q %v: %v, want %q", tc.repo, tc.urls, err, tc.want)
		}
	}
}

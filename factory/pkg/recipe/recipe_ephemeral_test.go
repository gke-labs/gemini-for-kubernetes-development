package recipe

import (
	"strings"
	"testing"
)

// ephemeral deletes the recipe's sandbox when its task completes, so it is
// refused on a recipe that runs in the item's shared fix sandbox, and taken
// on one of its own (own-sandbox, credentials: clone, as: merger).
func TestEphemeralNeedsASandboxOfItsOwn(t *testing.T) {
	base := "name: one-shot\non: [issue]\nas: coder\nstart:\n  steps:\n    - ask: hi\n"
	if _, err := Parse([]byte(base + "ephemeral: true\n")); err == nil || !strings.Contains(err.Error(), "own-sandbox") {
		t.Errorf("ephemeral on a shared sandbox: err = %v, want a refusal naming own-sandbox", err)
	}
	rec, err := Parse([]byte(base + "ephemeral: true\nown-sandbox: true\n"))
	if err != nil || !rec.Ephemeral || !rec.OwnSandbox() {
		t.Errorf("ephemeral with own-sandbox: %+v, %v", rec, err)
	}
	for _, name := range []string{"triage", "merge"} {
		if _, rec, err := Builtin(name); err != nil || !rec.Ephemeral {
			t.Errorf("built-in %s: ephemeral = %v, %v; want true", name, rec != nil && rec.Ephemeral, err)
		}
	}
}

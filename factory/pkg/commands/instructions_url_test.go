package commands

import (
	"context"
	"testing"
)

// A URL is an instruction's text, never a file the review must find: a
// bare link under Review Instructions does not fail the review (KCC
// #17958). A missing relative path still does.
func TestResolveInstructionURLIsText(t *testing.T) {
	ctx := context.Background()
	url := "https://compute.googleapis.com/compute/v1/projects/p/global/previewFeatures/x"
	got, isFile, err := resolveInstruction(ctx, nil, "o", "r", url)
	if err != nil || isFile || got != url {
		t.Errorf("resolveInstruction(URL) = %q, %v, %v; want the URL as text", got, isFile, err)
	}
	if _, _, err := resolveInstruction(ctx, nil, "o", "r", ".gemini/skills/missing/SKILL.md"); err == nil {
		t.Error("a missing instruction file was taken as text")
	}
}

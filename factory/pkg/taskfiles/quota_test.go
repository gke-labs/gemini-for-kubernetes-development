package taskfiles

import (
	"bytes"
	"testing"

	"github.com/gke-labs/gemini-for-kubernetes-development/factory/pkg/geminitokens"
)

func TestQuotaEvidencePrefersSupersetBuffer(t *testing.T) {
	window := []byte("window carries history from previous polls")
	oversized := bytes.Repeat([]byte("x"), len(window)+1)
	tests := []struct {
		name   string
		chunk  []byte
		window []byte
		want   []byte
	}{
		{name: "empty chunk falls back to window", chunk: nil, window: window, want: window},
		{name: "ordinary chunk is contained in the window", chunk: []byte("tail"), window: window, want: window},
		{name: "oversized chunk is the superset", chunk: oversized, window: window, want: oversized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := quotaEvidence(tc.chunk, tc.window); !bytes.Equal(got, tc.want) {
				t.Fatalf("quotaEvidence() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestModelExtractionSurvivesOversizedChunk reproduces the case where the model name is
// printed near the start of a poll chunk that is larger than the tracker's sliding window.
// The window only retains the trailing bytes, so the model must be recovered from the raw
// chunk - otherwise the key is marked quota-exceeded for every model instead of the one
// that actually failed.
func TestModelExtractionSurvivesOversizedChunk(t *testing.T) {
	tracker := geminitokens.NewQuotaStreamTracker()

	var chunk []byte
	chunk = append(chunk, []byte("Trying model: gemini-2.5-pro\n")...)
	chunk = append(chunk, bytes.Repeat([]byte("working on the task...\n"), 1000)...)
	chunk = append(chunk, []byte("Error: status: 429 Too Many Requests\n")...)
	if len(chunk) <= geminitokens.DefaultQuotaWindowSize {
		t.Fatalf("test setup: chunk must exceed the tracker window size")
	}

	tracker.ObservePoll(chunk)

	if model := extractModelFromLogs(tracker.Window()); model != "" {
		t.Fatalf("test setup: model unexpectedly still in the retained window (%q); the regression is not reproduced", model)
	}

	evidence := quotaEvidence(chunk, tracker.Window())
	if got, want := extractModelFromLogs(evidence), "gemini-2.5-pro"; got != want {
		t.Fatalf("extractModelFromLogs(evidence) = %q, want %q", got, want)
	}
}

func TestModelExtractionUsesWindowHistoryForSmallChunks(t *testing.T) {
	tracker := geminitokens.NewQuotaStreamTracker()
	tracker.ObservePoll([]byte("Trying model: gemini-2.5-flash\n"))

	// A later poll has no model line of its own; the window still carries it.
	newData := []byte("Error: status: 429 Too Many Requests\n")
	tracker.ObservePoll(newData)

	evidence := quotaEvidence(newData, tracker.Window())
	if got, want := extractModelFromLogs(evidence), "gemini-2.5-flash"; got != want {
		t.Fatalf("extractModelFromLogs(evidence) = %q, want %q", got, want)
	}
}

func TestFallbackLoopTracksFailedModelQuota(t *testing.T) {
	tracker := geminitokens.NewQuotaStreamTracker()

	// 1. Model 1 starts and encounters 429
	tracker.ObservePoll([]byte("Trying model: gemini-3.7-flash\n"))
	tracker.ObservePoll([]byte("Attempt 1 failed with status 429. Retrying with backoff... _ApiError: {\"error\":{\"message\":\"RESOURCE_EXHAUSTED\"}}\n"))

	// 2. Model 1 fails and switches to Model 2
	tracker.ObservePoll([]byte("Engine execution failed with model: gemini-3.7-flash. Retrying with next model...\nTrying model: gemini-3.6-flash\n"))

	newlyExceeded := tracker.NewlyExceededModels()
	if len(newlyExceeded) != 1 || newlyExceeded[0] != "gemini-3.7-flash" {
		t.Fatalf("expected [gemini-3.7-flash] to be newly marked as exceeded, got %v", newlyExceeded)
	}
	tracker.AckExceededModels(newlyExceeded...)

	// 3. Model 2 succeeds
	tracker.ObservePoll([]byte("Engine execution successful with model: gemini-3.6-flash\n"))

	if got := tracker.NewlyExceededModels(); len(got) != 0 {
		t.Fatalf("expected no new exceeded models, got %v", got)
	}

	allExceeded := tracker.ExceededModels()
	if len(allExceeded) != 1 || allExceeded[0] != "gemini-3.7-flash" {
		t.Fatalf("expected [gemini-3.7-flash] in ExceededModels, got %v", allExceeded)
	}
}

func TestModelExtractionWithSpecialCharacters(t *testing.T) {
	logs := []byte("Trying model: models/gemini-1.5-flash_preview\n")
	if got, want := extractModelFromLogs(logs), "models/gemini-1.5-flash_preview"; got != want {
		t.Fatalf("extractModelFromLogs(logs) = %q, want %q", got, want)
	}
}

func TestModelExtractionCaseInsensitive(t *testing.T) {
	logs := []byte("trying model: gemini-2.5-pro\n")
	if got, want := extractModelFromLogs(logs), "gemini-2.5-pro"; got != want {
		t.Fatalf("extractModelFromLogs(logs) = %q, want %q", got, want)
	}
}

func TestRecordExceededModelsAcknowledgesPendingModels(t *testing.T) {
	tracker := geminitokens.NewQuotaStreamTracker()
	tracker.ObservePoll([]byte("trying model: gemini-3.7-flash\n"))
	tracker.ObservePoll([]byte("status: 429 RESOURCE_EXHAUSTED\n"))
	tracker.ObservePoll([]byte("Engine execution failed with model: gemini-3.7-flash. Retrying with next model...\nTrying model: gemini-2.5-flash\n"))

	// Case 1: Key cannot be resolved -> models should still be acknowledged to prevent repeat polling loops,
	// and recordExceededModels returns the model that failed (gemini-3.7-flash)
	evidence := tracker.Window()
	model := recordExceededModels(evidence, tracker, nil)
	if model != "gemini-3.7-flash" {
		t.Fatalf("expected failed model gemini-3.7-flash, got %s", model)
	}
	if pending := tracker.NewlyExceededModels(); len(pending) != 0 {
		t.Fatalf("expected pending exceeded models to be cleared/acknowledged even when key is unresolved, got %v", pending)
	}

	// Case 2: Subsequent poll tick returns the last exceeded model (gemini-3.7-flash), avoiding falsely attributing to gemini-2.5-flash
	nextModel := recordExceededModels(evidence, tracker, nil)
	if nextModel != "gemini-3.7-flash" {
		t.Fatalf("expected last exceeded model gemini-3.7-flash, got %s", nextModel)
	}

	// Case 3: When no models have exceeded quota, recordExceededModels returns ""
	freshTracker := geminitokens.NewQuotaStreamTracker()
	freshTracker.ObservePoll([]byte("Trying model: gemini-2.5-pro\n"))
	freshTracker.ObservePoll([]byte("Working on task...\n"))
	if got := recordExceededModels(freshTracker.Window(), freshTracker, nil); got != "" {
		t.Fatalf("expected empty model string when no quota exceeded, got %s", got)
	}
}

// A recipe's run step that prints a Google API's quota error - a PR's failing
// checks, say, quoting "429 ... requests per day" from the service under test
// - is not the engine out of quota: the task is not killed, and no key is
// marked exhausted. (KCC #17440's file-validate-bug was killed this way 13s
// into every run for a day.) The same text from an ask step is the engine's.
func TestQuotaWatchReadsOnlyAskSteps(t *testing.T) {
	isolateQuotaFile(t)
	quoted := "Error 429: Quota exceeded for quota metric 'CMEK config write requests' and limit 'CMEK config write requests per day' of service 'discoveryengine.googleapis.com'\n"
	log := "::step 1:clone (uses)\nRunning cloneRepo...\n" +
		"::step 3:run (run)\n# Failing checks\n" + quoted +
		"::step 4:ask (ask)\nThinking about the failures...\n"

	q := NewQuotaWatch(map[string]string{})
	// In chunks that split lines, as a log is read while it grows.
	for i := 0; i < len(log); i += 17 {
		end := min(i+17, len(log))
		if err := q.Poll([]byte(log[i:end])); err != nil {
			t.Fatalf("a run step's output killed the task: %v", err)
		}
	}
	if err := q.Final(nil, false); err != nil {
		t.Fatalf("a run step's output failed the task at its end: %v", err)
	}

	engine := NewQuotaWatch(map[string]string{})
	_ = engine.Poll([]byte("::step 1:run (run)\nok\n::step 2:ask (ask)\n"))
	err := engine.Poll([]byte("Engine error: Quota exceeded for quota metric 'Generate requests per day'\n"))
	if err == nil {
		err = engine.Final(nil, true)
	}
	if err == nil {
		t.Errorf("an ask step's quota error was not taken for the engine's")
	}
}

// A log with no step headers - a task that is not a recipe's - is read
// whole, as before.
func TestQuotaWatchReadsALogWithoutStepsWhole(t *testing.T) {
	isolateQuotaFile(t)
	q := NewQuotaWatch(map[string]string{})
	err := q.Poll([]byte("Trying model: gemini-2.5-pro\nError: Quota exceeded for quota metric 'Generate requests per day'\n"))
	if err == nil {
		err = q.Final(nil, true)
	}
	if err == nil {
		t.Errorf("a quota error in a log without steps was missed")
	}
}

func TestStepFilterKeepsAskLinesAcrossChunks(t *testing.T) {
	var f stepFilter
	var got []byte
	for _, c := range []string{"pre\n::step 1:x (ru", "n)\nrun out", "put\n::step 2:y (ask)\nengine ", "line\n::step 3:z (uses)\nclone\n", "::step 4:w (ask)\ntail"} {
		got = append(got, f.filter([]byte(c), false)...)
	}
	got = append(got, f.filter(nil, true)...)
	if want := "pre\nengine line\ntail"; string(got) != want {
		t.Errorf("filtered %q, want %q", got, want)
	}
}

// isolateQuotaFile points the quota-exceeded list at a test directory.
func isolateQuotaFile(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("FACTORY_CONFIG", dir+"/.factory.cfg")
	t.Setenv("HOME", dir)
}

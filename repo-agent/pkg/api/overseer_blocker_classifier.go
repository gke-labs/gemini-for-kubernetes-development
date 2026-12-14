package api

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// blockerClassifier summarizes GitHub rate limits, constructs fleet-wide gate
// alerts, normalizes worker blocker reasons, and aggregates blocker buckets.
type blockerClassifier struct{}

func newBlockerClassifier() *blockerClassifier {
	return &blockerClassifier{}
}

// summarizeGitHubLimits converts watch GitHub usage telemetry into sorted
// headroom entries (lowest remaining ratio first so pressured tokens surface).
func (c *blockerClassifier) summarizeGitHubLimits(gh *watchGitHubUsage) []GitHubRateLimitItem {
	if gh == nil {
		return nil
	}
	chargedByTok := make(map[string]int, len(gh.Tokens))
	err403ByTok := make(map[string]int, len(gh.Tokens))
	for _, t := range gh.Tokens {
		chargedByTok[t.Name] = t.Charged
		err403ByTok[t.Name] = t.Statuses[403]
	}

	var out []GitHubRateLimitItem
	for tok, resources := range gh.RateLimits {
		for resName, rl := range resources {
			if resName != "core" && resName != "graphql" {
				continue
			}
			item := GitHubRateLimitItem{
				Token:     tok,
				Resource:  resName,
				Limit:     rl.Limit,
				Remaining: rl.Remaining,
				Used:      rl.Used,
				Charged:   chargedByTok[tok],
				Errors403: err403ByTok[tok],
			}
			if !rl.Reset.IsZero() {
				item.Reset = rl.Reset.UTC().Format(time.RFC3339)
			}
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ri := float64(out[i].Remaining) / float64(max(out[i].Limit, 1))
		rj := float64(out[j].Remaining) / float64(max(out[j].Limit, 1))
		if ri != rj {
			return ri < rj
		}
		if out[i].Token != out[j].Token {
			return out[i].Token < out[j].Token
		}
		return out[i].Resource < out[j].Resource
	})
	return out
}

// buildFleetBlockers surfaces active fleet-wide gates throttling or halting
// worker dispatch without emitting expired rate-limit alerts or duplicate timestamps.
func (c *blockerClassifier) buildFleetBlockers(
	now time.Time,
	modes OverseerModesSummary,
	disp *QueueDispatcherStatus,
	backoffActive bool,
	backoffUntil time.Time,
	capacityFull bool,
	occupiedSlots int,
	capSummary WorkerCapacitySummary,
	tokens *watchTokensStatus,
	ghLimits []GitHubRateLimitItem,
) []FleetBlocker {
	blocks := make([]FleetBlocker, 0)
	if modes.UpgradeMode || (disp != nil && disp.DrainMode) {
		blocks = append(blocks, buildDrainBlocker(modes, capSummary.QueuedTasks))
	}
	if backoffActive {
		blocks = append(blocks, FleetBlocker{
			ID:            "engine-backoff",
			Category:      "engine_backoff",
			Severity:      "critical",
			Title:         "Engine Capacity Backoff Active",
			Detail:        "Model returned 429/503 capacity error; new tasks paused.",
			Until:         backoffUntil.UTC().Format(time.RFC3339),
			AffectedCount: capSummary.QueuedTasks,
		})
	}
	if capacityFull && capSummary.QueuedTasks > 0 {
		blocks = append(blocks, FleetBlocker{
			ID:            "capacity-full",
			Category:      "capacity_full",
			Severity:      "warning",
			Title:         fmt.Sprintf("Worker Concurrency Cap Reached (%d / %d)", occupiedSlots, capSummary.MaxPending),
			Detail:        fmt.Sprintf("%d queued task(s) waiting for an active worker slot to free up.", capSummary.QueuedTasks),
			AffectedCount: capSummary.QueuedTasks,
		})
	}
	if b, ok := buildGeminiKeysBlocker(tokens); ok {
		blocks = append(blocks, b)
	}
	blocks = append(blocks, buildGitHubLimitBlockers(now, ghLimits)...)
	if b, ok := buildRestrictedModesBlocker(modes); ok {
		blocks = append(blocks, b)
	}
	return blocks
}

func buildDrainBlocker(modes OverseerModesSummary, queuedTasks int) FleetBlocker {
	detail := "Dispatcher will not claim new tasks until drain / upgrade mode clears."
	if modes.UpgradeTimestamp != "" {
		detail = fmt.Sprintf("Upgrade mode active since %s; draining in-flight tasks.", modes.UpgradeTimestamp)
	}
	return FleetBlocker{
		ID:            "drain-upgrade",
		Category:      "drain_upgrade",
		Severity:      "critical",
		Title:         "Overseer Drain / Upgrade Mode Active",
		Detail:        detail,
		AffectedCount: queuedTasks,
	}
}

func buildGeminiKeysBlocker(tokens *watchTokensStatus) (FleetBlocker, bool) {
	if tokens == nil || tokens.Total <= 0 {
		return FleetBlocker{}, false
	}
	if tokens.Active == 0 {
		return FleetBlocker{
			ID:       "gemini-keys-exhausted",
			Category: "gemini_keys_exhausted",
			Severity: "critical",
			Title:    fmt.Sprintf("No Active Gemini API Keys (0 / %d)", tokens.Total),
			Detail:   fmt.Sprintf("%d quota-exceeded, %d suspended.", tokens.QuotaExceeded, tokens.Suspended),
		}, true
	}
	if tokens.QuotaExceeded+tokens.Suspended > 0 {
		return FleetBlocker{
			ID:       "gemini-keys-degraded",
			Category: "gemini_keys_exhausted",
			Severity: "warning",
			Title:    fmt.Sprintf("Gemini Key Pool Degraded (%d / %d active)", tokens.Active, tokens.Total),
			Detail:   fmt.Sprintf("%d quota-exceeded, %d suspended.", tokens.QuotaExceeded, tokens.Suspended),
		}, true
	}
	return FleetBlocker{}, false
}

func buildGitHubLimitBlockers(now time.Time, ghLimits []GitHubRateLimitItem) []FleetBlocker {
	var blocks []FleetBlocker
	for _, rl := range ghLimits {
		if rl.Limit <= 0 {
			continue
		}
		if rl.Reset != "" {
			if resetAt, err := time.Parse(time.RFC3339, rl.Reset); err == nil && !resetAt.After(now) {
				// Rate-limit window already reset since the token's last recorded call.
				continue
			}
		}
		if rl.Remaining == 0 {
			blocks = append(blocks, FleetBlocker{
				ID:       fmt.Sprintf("github-rl-%s-%s", rl.Token, rl.Resource),
				Category: "github_rate_limit",
				Severity: "critical",
				Title:    fmt.Sprintf("GitHub %s Rate Limit Exhausted (%s)", rl.Resource, rl.Token),
				Detail:   fmt.Sprintf("0 / %d remaining.", rl.Limit),
				Until:    rl.Reset,
			})
		} else if rl.Remaining*10 < rl.Limit {
			blocks = append(blocks, FleetBlocker{
				ID:       fmt.Sprintf("github-rl-%s-%s", rl.Token, rl.Resource),
				Category: "github_rate_limit",
				Severity: "warning",
				Title:    fmt.Sprintf("GitHub %s Rate Limit Low (%s: %d / %d)", rl.Resource, rl.Token, rl.Remaining, rl.Limit),
				Detail:   "Less than 10% quota left.",
				Until:    rl.Reset,
			})
		}
	}
	return blocks
}

func buildRestrictedModesBlocker(modes OverseerModesSummary) (FleetBlocker, bool) {
	var disabledParts []string
	if modes.Issue != "" && modes.Issue != "enabled" {
		disabledParts = append(disabledParts, "issues="+modes.Issue)
	}
	if modes.PR != "" && modes.PR != "enabled" {
		disabledParts = append(disabledParts, "prs="+modes.PR)
	}
	if modes.Chores != "" && modes.Chores != "enabled" {
		disabledParts = append(disabledParts, "chores="+modes.Chores)
	}
	if len(modes.DisabledRules) > 0 {
		disabledParts = append(disabledParts, "disabled rules: "+strings.Join(modes.DisabledRules, ", "))
	}
	if len(disabledParts) == 0 {
		return FleetBlocker{}, false
	}
	return FleetBlocker{
		ID:       "modes-restricted",
		Category: "mode_disabled",
		Severity: "info",
		Title:    "Watch Scope Restricted",
		Detail:   strings.Join(disabledParts, " · "),
	}, true
}

type blockerMeta struct {
	label    string
	layer    string
	severity string
	order    int
}

var blockerCatalog = map[string]blockerMeta{
	"pod_unschedulable": {label: "Pod Unschedulable (Cluster Capacity)", layer: "infra", severity: "critical", order: 1},
	"pod_evicted":       {label: "Pod Evicted", layer: "infra", severity: "critical", order: 2},
	"pod_failed":        {label: "Pod Failed / CrashLoop / OOM", layer: "infra", severity: "critical", order: 3},
	"requires_human":    {label: "Requires Human Intervention", layer: "work", severity: "critical", order: 4},
	"task_apply_failed": {label: "Task / Apply Failed", layer: "work", severity: "critical", order: 5},
	"run_failed":        {label: "Agent Run Failed", layer: "work", severity: "warning", order: 6},
	"engine_backoff":    {label: "Engine Capacity Backoff (429/503)", layer: "fleet", severity: "critical", order: 7},
	"drain_upgrade":     {label: "Drain / Upgrade Mode", layer: "fleet", severity: "warning", order: 8},
	"capacity_full":     {label: "Worker Capacity Cap Reached", layer: "fleet", severity: "warning", order: 9},
	"dispatcher_error":  {label: "Dispatcher Probe / Start Error", layer: "infra", severity: "warning", order: 10},
	"sandbox_busy":      {label: "Sandbox Busy (Lease Contention)", layer: "work", severity: "warning", order: 11},
	"cooldown":          {label: "Waiting on Cooldown", layer: "work", severity: "info", order: 12},
	"pod_starting":      {label: "Pod Starting / Waiting for Node", layer: "infra", severity: "info", order: 13},
	"max_actions":       {label: "Per-Cycle Action Cap", layer: "fleet", severity: "info", order: 14},
}

const (
	maxBlockerSampleReasons = 5
	maxTopBlockerReasons    = 10
)

// aggregate groups blocked workers by blocker category and normalized
// root-cause reason with deterministic ordering so sum(buckets.Count) matches
// capacity.blockedItems.
func (c *blockerClassifier) aggregate(workers []WorkerNode) ([]BlockerBucket, []BlockerReasonSummary) {
	byCat := make(map[string]*BlockerBucket)
	seenSamples := make(map[string]map[string]bool)
	byReason := make(map[string]*BlockerReasonSummary)

	for _, w := range workers {
		if w.State != "blocked" || w.BlockCategory == "" {
			continue
		}
		meta := lookupBlockerMeta(w.BlockCategory, w.BlockLayer)
		recordCategoryBucket(byCat, seenSamples, w, meta)
		recordReasonSummary(byReason, w, meta)
	}

	return sortBlockerBuckets(byCat), sortBlockerReasons(byReason)
}

func lookupBlockerMeta(category, fallbackLayer string) blockerMeta {
	if meta, ok := blockerCatalog[category]; ok {
		return meta
	}
	layer := fallbackLayer
	if layer == "" {
		layer = "work"
	}
	return blockerMeta{label: category, layer: layer, severity: "warning", order: 99}
}

func recordCategoryBucket(
	byCat map[string]*BlockerBucket,
	seenSamples map[string]map[string]bool,
	w WorkerNode,
	meta blockerMeta,
) {
	b := byCat[w.BlockCategory]
	if b == nil {
		b = &BlockerBucket{
			Category: w.BlockCategory,
			Label:    meta.label,
			Layer:    meta.layer,
			Severity: meta.severity,
		}
		byCat[w.BlockCategory] = b
		seenSamples[w.BlockCategory] = make(map[string]bool)
	}
	b.Count++
	b.ItemIDs = append(b.ItemIDs, w.ID)
	if w.BlockDetail != "" && len(b.SampleReasons) < maxBlockerSampleReasons && !seenSamples[w.BlockCategory][w.BlockDetail] {
		seenSamples[w.BlockCategory][w.BlockDetail] = true
		b.SampleReasons = append(b.SampleReasons, w.BlockDetail)
	}
}

func recordReasonSummary(byReason map[string]*BlockerReasonSummary, w WorkerNode, meta blockerMeta) {
	reasonText := classifyBlockerReason(w.BlockCategory, w.BlockDetail)
	rk := w.BlockCategory + "\x00" + reasonText
	rs := byReason[rk]
	if rs == nil {
		rs = &BlockerReasonSummary{
			Category: w.BlockCategory,
			Layer:    meta.layer,
			Severity: meta.severity,
			Reason:   reasonText,
		}
		byReason[rk] = rs
	}
	rs.Count++
	rs.ItemIDs = append(rs.ItemIDs, w.ID)
}

const maxBlockerReasonRunes = 72

func classifyBlockerReason(category, detail string) string {
	d := strings.TrimSpace(detail)
	low := strings.ToLower(d)
	switch category {
	case "pod_unschedulable":
		return classifyUnschedulableReason(d, low)
	case "pod_failed":
		return prefixedReason("Pod failed", d)
	case "pod_evicted":
		return prefixedReason("Pod evicted", d)
	case "requires_human":
		clean := strings.TrimPrefix(d, "requires human: ")
		if clean != "" {
			return "Requires human: " + truncateReasonRunes(clean, maxBlockerReasonRunes)
		}
		return "Requires human intervention"
	case "task_apply_failed", "run_failed":
		return classifyRunFailureReason(d, low)
	case "dispatcher_error":
		return prefixedReason("Dispatcher error", d)
	case "sandbox_busy":
		return "Queued task waiting on active sandbox lease"
	case "cooldown":
		return "Holding back for cooldown window"
	case "capacity_full":
		return "Waiting for free worker concurrency slot"
	case "engine_backoff":
		return "Paused by global engine capacity backoff"
	case "drain_upgrade":
		return "Paused by Overseer drain / upgrade mode"
	case "pod_starting":
		return prefixedReason("Pod starting", d)
	default:
		if d != "" {
			return truncateReasonRunes(d, maxBlockerReasonRunes)
		}
		return category
	}
}

func classifyUnschedulableReason(detail, low string) string {
	switch {
	case strings.Contains(low, "insufficient cpu"):
		return "Pod Unschedulable: Insufficient CPU"
	case strings.Contains(low, "insufficient memory"):
		return "Pod Unschedulable: Insufficient memory"
	case strings.Contains(low, "ephemeral-storage"):
		return "Pod Unschedulable: Insufficient ephemeral storage"
	case strings.Contains(low, "persistentvolumeclaim") || strings.Contains(low, "volume"):
		return "Pod Unschedulable: Volume / PVC binding"
	default:
		return prefixedReason("Pod Unschedulable", detail)
	}
}

func classifyRunFailureReason(detail, low string) string {
	clean := strings.TrimPrefix(detail, "exit status 1: ")
	switch {
	case strings.Contains(low, "push lease"):
		return "Git push lease / branch conflict"
	case strings.Contains(low, "429") || strings.Contains(low, "503") || strings.Contains(low, "capacity") || strings.Contains(low, "quota"):
		return "Model / API capacity (429/503)"
	case strings.Contains(low, "deadline exceeded") || strings.Contains(low, "timed out") || strings.Contains(low, "timeout"):
		return "Task execution timeout"
	case strings.Contains(low, "applying the change"):
		return "Applying agent Change to GitHub failed"
	case strings.Contains(low, "not in the configured bot pool") || strings.Contains(low, "no merger account"):
		return "Bot role / pool configuration mismatch"
	default:
		if clean != "" {
			return truncateReasonRunes(clean, maxBlockerReasonRunes)
		}
		return "Run failed"
	}
}

func prefixedReason(prefix, detail string) string {
	if detail != "" {
		return prefix + ": " + truncateReasonRunes(detail, maxBlockerReasonRunes)
	}
	return prefix
}

func truncateReasonRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

func sortBlockerBuckets(byCat map[string]*BlockerBucket) []BlockerBucket {
	buckets := make([]BlockerBucket, 0, len(byCat))
	for _, b := range byCat {
		buckets = append(buckets, *b)
	}
	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i].Count != buckets[j].Count {
			return buckets[i].Count > buckets[j].Count
		}
		oi := lookupBlockerMeta(buckets[i].Category, buckets[i].Layer).order
		oj := lookupBlockerMeta(buckets[j].Category, buckets[j].Layer).order
		if oi != oj {
			return oi < oj
		}
		return buckets[i].Category < buckets[j].Category
	})
	return buckets
}

func sortBlockerReasons(byReason map[string]*BlockerReasonSummary) []BlockerReasonSummary {
	reasons := make([]BlockerReasonSummary, 0, len(byReason))
	for _, r := range byReason {
		reasons = append(reasons, *r)
	}
	sort.Slice(reasons, func(i, j int) bool {
		if reasons[i].Count != reasons[j].Count {
			return reasons[i].Count > reasons[j].Count
		}
		if reasons[i].Reason != reasons[j].Reason {
			return reasons[i].Reason < reasons[j].Reason
		}
		return reasons[i].Category < reasons[j].Category
	})
	if len(reasons) > maxTopBlockerReasons {
		reasons = reasons[:maxTopBlockerReasons]
	}
	return reasons
}

package api

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/gke-labs/gemini-for-kubernetes-development/repo-agent/pkg/models"
)

// workersGraphBuilder assembles an OverseerWorkersGraph snapshot from K8s
// resources and watch telemetry using injected single-responsibility collaborators.
type workersGraphBuilder struct {
	diagnoser        *podDiagnoser
	classifier       *blockerClassifier
	fallbackTimeline *fallbackTimelineBuilder
}

func newWorkersGraphBuilder(
	diagnoser *podDiagnoser,
	classifier *blockerClassifier,
	fallbackTimeline *fallbackTimelineBuilder,
) *workersGraphBuilder {
	if diagnoser == nil {
		diagnoser = newPodDiagnoser()
	}
	if classifier == nil {
		classifier = newBlockerClassifier()
	}
	if fallbackTimeline == nil {
		fallbackTimeline = newFallbackTimelineBuilder()
	}
	return &workersGraphBuilder{
		diagnoser:        diagnoser,
		classifier:       classifier,
		fallbackTimeline: fallbackTimeline,
	}
}

type workersGraphInput struct {
	now       time.Time
	name      string
	overseer  *unstructured.Unstructured
	sandboxes []unstructured.Unstructured
	pods      []corev1.Pod
	watch     watchSnapshot
	window    string
}

type graphBuildContext struct {
	now              time.Time
	namespace        string
	roles            map[string][]string
	botToRole        map[string]string
	modes            OverseerModesSummary
	podDiagBySandbox map[string]PodDiagnosis
	disp             *QueueDispatcherStatus
	maxPending       int
	maxActions       int
	drainMode        bool
	backoffUntil     time.Time
	backoffActive    bool
	cycleHalted      string
	blockedTasks     map[string]string
	activeLeases     map[string]string
	capacityFull     bool
	occupiedSlots    int
}

// build orchestrates worker node construction, capacity accounting, fleet
// blocker classification, blocker aggregation, and timeline selection.
func (b *workersGraphBuilder) build(in workersGraphInput) OverseerWorkersGraph {
	namespace := "overseer-" + in.name
	workItems := buildOverseerWork(namespace, in.sandboxes, in.pods, in.watch.queue)
	bc := b.newBuildContext(in, namespace, workItems)

	workers, capSummary := b.buildWorkersAndCapacity(bc, in, workItems)
	sortWorkersDeterministically(workers)

	ghLimits := b.classifier.summarizeGitHubLimits(in.watch.ghUsage)
	fleetBlocks := b.classifier.buildFleetBlockers(
		bc.now,
		bc.modes,
		bc.disp,
		bc.backoffActive,
		bc.backoffUntil,
		bc.capacityFull,
		bc.occupiedSlots,
		capSummary,
		in.watch.tokens,
		ghLimits,
	)
	blockers, topReasons := b.classifier.aggregate(workers)
	resources := buildResourceHealth(bc.roles, bc.modes, in.watch.tokens, ghLimits)
	timeline := b.selectTimeline(in.now, in.window, bc.maxPending, workItems, in.watch.queue, in.watch.timeline)
	recentDrops, rulesSummary := extractQueueExtras(in.watch.queue)

	return OverseerWorkersGraph{
		Overseer:      in.name,
		GeneratedAt:   in.now.UTC().Format(time.RFC3339),
		DaemonSyncing: in.watch.syncing,
		Warnings:      in.watch.warnings,
		Capacity:      capSummary,
		FleetBlocks:   fleetBlocks,
		Resources:     resources,
		Workers:       workers,
		Blockers:      blockers,
		TopReasons:    topReasons,
		RecentDrops:   recentDrops,
		Timeline:      timeline,
		Rules:         rulesSummary,
	}
}

func (b *workersGraphBuilder) newBuildContext(
	in workersGraphInput,
	namespace string,
	workItems []OverseerWorkItem,
) *graphBuildContext {
	roles, botToRole, modes := extractOverseerConfig(in.overseer)
	podsBySandbox := b.diagnoser.indexBySandbox(in.pods)
	podDiagBySandbox := b.diagnoseSandboxes(in.sandboxes, podsBySandbox)

	bc := &graphBuildContext{
		now:              in.now.UTC(),
		namespace:        namespace,
		roles:            roles,
		botToRole:        botToRole,
		modes:            modes,
		podDiagBySandbox: podDiagBySandbox,
		drainMode:        modes.UpgradeMode,
	}
	bc.applyDispatcher(in.watch.queue)
	bc.computeCapacityPressure(workItems, in.watch.queue)
	return bc
}

func (b *workersGraphBuilder) diagnoseSandboxes(
	sandboxes []unstructured.Unstructured,
	podsBySandbox map[string]*corev1.Pod,
) map[string]PodDiagnosis {
	diag := make(map[string]PodDiagnosis, len(sandboxes))
	for i := range sandboxes {
		sb := &sandboxes[i]
		diag[sb.GetName()] = b.diagnoser.diagnose(sb, podsBySandbox[sb.GetName()])
	}
	return diag
}

func extractOverseerConfig(ov *unstructured.Unstructured) (roles map[string][]string, botToRole map[string]string, modes OverseerModesSummary) {
	roles = map[string][]string{}
	botToRole = map[string]string{}
	if ov == nil {
		return
	}
	annotations := ov.GetAnnotations()
	if annotations["overseer.gemini.google.com/upgrade-mode"] == "true" {
		modes.UpgradeMode = true
		modes.UpgradeTimestamp = annotations["overseer.gemini.google.com/upgrade-timestamp"]
	}
	if v, ok, _ := unstructured.NestedString(ov.Object, "spec", "repo", "issueMode"); ok {
		modes.Issue = v
	}
	if v, ok, _ := unstructured.NestedString(ov.Object, "spec", "repo", "prMode"); ok {
		modes.PR = v
	}
	if v, ok, _ := unstructured.NestedString(ov.Object, "spec", "chores", "mode"); ok {
		modes.Chores = v
	}
	if v, ok, _ := unstructured.NestedStringSlice(ov.Object, "spec", "rules", "disabled"); ok && len(v) > 0 {
		modes.DisabledRules = v
	}
	extractRolesFromOverseer(ov, roles, botToRole)
	return
}

func extractRolesFromOverseer(ov *unstructured.Unstructured, roles map[string][]string, botToRole map[string]string) {
	rawRoles, ok, _ := unstructured.NestedMap(ov.Object, "spec", "roles")
	if !ok {
		return
	}
	for roleName, val := range rawRoles {
		roleMap, ok := val.(map[string]any)
		if !ok {
			continue
		}
		rawUsers, ok := roleMap["users"].([]any)
		if !ok {
			continue
		}
		var users []string
		for _, u := range rawUsers {
			if s, ok := u.(string); ok && s != "" {
				users = append(users, s)
				botToRole[strings.ToLower(s)] = roleName
			}
		}
		if len(users) > 0 {
			roles[roleName] = users
		}
	}
}

func (bc *graphBuildContext) applyDispatcher(q *QueueResponse) {
	if q == nil || q.Dispatcher == nil {
		return
	}
	disp := q.Dispatcher
	bc.disp = disp
	bc.maxPending = disp.MaxPending
	bc.maxActions = disp.MaxActions
	if disp.DrainMode {
		bc.drainMode = true
	}
	if disp.EngineBackoffUntil != "" {
		if parsed, err := time.Parse(time.RFC3339, disp.EngineBackoffUntil); err == nil && parsed.After(bc.now) {
			bc.backoffUntil = parsed
			bc.backoffActive = true
		}
	}
	bc.cycleHalted = disp.CycleHaltedReason
	bc.blockedTasks = disp.BlockedTasks
	bc.activeLeases = disp.ActiveLeases
}

func (bc *graphBuildContext) computeCapacityPressure(workItems []OverseerWorkItem, q *QueueResponse) {
	occupied := 0
	for _, it := range workItems {
		if it.Section == "working" {
			occupied++
		}
	}
	queued := 0
	if q != nil {
		queued = len(q.Incoming)
		if len(q.Processing) > occupied {
			occupied = len(q.Processing)
		}
	}
	if len(bc.activeLeases) > occupied {
		occupied = len(bc.activeLeases)
	}
	bc.occupiedSlots = occupied
	bc.capacityFull = queued > 0 && ((bc.cycleHalted == "max-pending") || (bc.maxPending > 0 && occupied >= bc.maxPending))
}

func (b *workersGraphBuilder) buildWorkersAndCapacity(
	bc *graphBuildContext,
	in workersGraphInput,
	workItems []OverseerWorkItem,
) ([]WorkerNode, WorkerCapacitySummary) {
	capSummary := WorkerCapacitySummary{
		MaxPending:      bc.maxPending,
		MaxActions:      bc.maxActions,
		QueuedTasks:     countIncomingTasks(in.watch.queue),
		CriticalQueued:  countCriticalTasks(in.watch.queue),
		PausedSandboxes: countPausedSandboxes(bc.namespace, in.sandboxes, bc.podDiagBySandbox),
	}

	workers := make([]WorkerNode, 0, len(workItems))
	for _, it := range workItems {
		nodes := bc.buildNodesForWorkItem(it)
		for _, node := range nodes {
			workers = append(workers, node)
			tallyWorkerCapacity(&capSummary, node)
		}
	}

	choreNodes := bc.buildUnattachedChoreNodes(in.watch.queue, workItems)
	for _, node := range choreNodes {
		workers = append(workers, node)
		tallyWorkerCapacity(&capSummary, node)
	}
	return workers, capSummary
}

func countIncomingTasks(q *QueueResponse) int {
	if q == nil {
		return 0
	}
	return len(q.Incoming)
}

func countCriticalTasks(q *QueueResponse) int {
	if q == nil {
		return 0
	}
	count := 0
	for _, t := range q.Incoming {
		if strings.EqualFold(t.Priority, "critical") {
			count++
		}
	}
	return count
}

func countPausedSandboxes(
	namespace string,
	sandboxes []unstructured.Unstructured,
	podDiagBySandbox map[string]PodDiagnosis,
) int {
	paused := 0
	for i := range sandboxes {
		sb := &sandboxes[i]
		name := sb.GetName()
		if name == namespace || isOverseerControllerSandbox(sb) {
			continue
		}
		if podDiagBySandbox[name].State == "paused" {
			paused++
		}
	}
	return paused
}

func isOverseerControllerSandbox(sb *unstructured.Unstructured) bool {
	labels := sb.GetLabels()
	sType := labels["sandbox.gemini.google.com/type"]
	if sType == "" {
		sType = labels["sandbox-type"]
	}
	return sType == "overseer"
}

func tallyWorkerCapacity(capSummary *WorkerCapacitySummary, node WorkerNode) {
	switch node.State {
	case "active":
		capSummary.ActiveWorkers++
	case "starting":
		capSummary.StartingWorkers++
	case "blocked":
		capSummary.BlockedItems++
		switch node.BlockLayer {
		case "infra":
			capSummary.InfraBlocked++
		case "work":
			capSummary.WorkBlocked++
		case "fleet":
			capSummary.FleetBlocked++
		}
		if node.BlockCategory == "pod_unschedulable" {
			capSummary.UnschedulablePods++
		}
	case "paused":
		capSummary.IdleItems++
	}
}

func (bc *graphBuildContext) buildNodesForWorkItem(it OverseerWorkItem) []WorkerNode {
	primarySB, primaryDiag := bc.selectPrimarySandbox(it.Sandboxes)
	activeSession, failedSession, latestSession := scanItemSessions(it.Sessions)
	processingQ, incomingTasks := scanItemQueue(it.Queued)

	var firstIncoming *OverseerQueuedTask
	if len(incomingTasks) > 0 {
		firstIncoming = &incomingTasks[0]
	}

	node := WorkerNode{
		ID:        it.Key,
		Kind:      it.Kind,
		Number:    it.Number,
		PR:        it.PR,
		Title:     it.Title,
		HTMLURL:   it.HTMLURL,
		PRURL:     it.PRURL,
		UpdatedAt: it.UpdatedAt,
	}
	if it.Cooldown != nil {
		node.CooldownUntil = it.Cooldown.Until
	}
	bc.applySandboxMetadata(&node, primarySB, primaryDiag)
	bc.applyWorkIdentity(&node, it, activeSession, failedSession, latestSession, processingQ, firstIncoming)
	consumedFirstIncoming := bc.classifyPrimaryNodeState(&node, it, primarySB, primaryDiag, activeSession, failedSession, processingQ, firstIncoming)

	nodes := []WorkerNode{node}
	startIdx := 0
	if consumedFirstIncoming {
		startIdx = 1
	}
	for i := startIdx; i < len(incomingTasks); i++ {
		nodes = append(nodes, bc.buildExtraQueuedNode(it, node, incomingTasks[i]))
	}
	return nodes
}

func (bc *graphBuildContext) selectPrimarySandbox(sandboxes []OverseerWorkSandbox) (*OverseerWorkSandbox, PodDiagnosis) {
	var primary *OverseerWorkSandbox
	var primaryDiag PodDiagnosis
	bestPrio := 99
	for i := range sandboxes {
		sb := sandboxes[i]
		diag := bc.podDiagBySandbox[sb.Name]
		if diag.State == "" {
			diag.State = sb.Pod
		}
		prio := sandboxDiagnosisPriority(sb, diag)
		if prio < bestPrio {
			bestPrio = prio
			sbCopy := sb
			primary = &sbCopy
			primaryDiag = diag
		}
	}
	return primary, primaryDiag
}

func sandboxDiagnosisPriority(sb OverseerWorkSandbox, diag PodDiagnosis) int {
	if sb.RequiresHuman != "" {
		return 0
	}
	switch diag.State {
	case "unschedulable", "evicted", "failed":
		return 1
	case "running":
		return 2
	case "starting":
		return 3
	default:
		return 4
	}
}

func scanItemSessions(sessions []models.RunSession) (active, failed, latest *models.RunSession) {
	for i := range sessions {
		s := &sessions[i]
		if latest == nil {
			latest = s
		}
		if s.Status == "running" && active == nil {
			active = s
		}
		if s.Status == "failed" && failed == nil {
			failed = s
		}
	}
	return active, failed, latest
}

func scanItemQueue(queued []OverseerQueuedTask) (processing *OverseerQueuedTask, incoming []OverseerQueuedTask) {
	for i := range queued {
		qt := queued[i]
		if qt.State == "processing" && processing == nil {
			copyQ := qt
			processing = &copyQ
		} else if qt.State == "incoming" {
			incoming = append(incoming, qt)
		}
	}
	return processing, incoming
}

func (bc *graphBuildContext) applySandboxMetadata(node *WorkerNode, sb *OverseerWorkSandbox, diag PodDiagnosis) {
	if sb == nil {
		return
	}
	node.Sandbox = sb.Name
	node.Bot = sb.User
	node.Engine = sb.Engine
	node.PodState = diag.State
	node.PodReason = diag.Reason
	node.PodMessage = diag.Message
	node.PendingSince = diag.PendingSince
}

func (bc *graphBuildContext) syncSandboxMetadataByName(node *WorkerNode, sandboxes []OverseerWorkSandbox, targetName string) {
	if targetName == "" || targetName == node.Sandbox {
		return
	}
	for i := range sandboxes {
		if sandboxes[i].Name == targetName {
			sb := sandboxes[i]
			diag := bc.podDiagBySandbox[sb.Name]
			if diag.State == "" {
				diag.State = sb.Pod
			}
			bc.applySandboxMetadata(node, &sb, diag)
			return
		}
	}
	node.Sandbox = targetName
}

func (bc *graphBuildContext) applyWorkIdentity(
	node *WorkerNode,
	it OverseerWorkItem,
	activeSession, failedSession, latestSession *models.RunSession,
	processingQ, firstIncoming *OverseerQueuedTask,
) {
	switch {
	case activeSession != nil:
		bc.applySessionIdentity(node, it.Sandboxes, activeSession)
	case processingQ != nil:
		applyQueuedIdentity(node, processingQ, false)
	case firstIncoming != nil:
		applyQueuedIdentity(node, firstIncoming, true)
	case failedSession != nil:
		bc.applySessionIdentity(node, it.Sandboxes, failedSession)
	case it.Failure != nil:
		node.Recipe = firstString(it.Failure.Recipe, it.Failure.Type)
		if node.UpdatedAt == "" {
			node.UpdatedAt = it.Failure.At
		}
	case latestSession != nil:
		bc.applySessionIdentity(node, it.Sandboxes, latestSession)
	case it.Workflow:
		node.Recipe = "workflow"
	default:
		node.Recipe = "task"
	}

	if node.Recipe == "" {
		node.Recipe = "task"
	}
	node.Group = resolveRecipeGroup(node.Recipe)
	if node.Engine == "" {
		node.Engine = "gemini"
	}
	if node.Bot != "" {
		node.Role = bc.botToRole[strings.ToLower(node.Bot)]
	}
	if node.Title == "" {
		node.Title = defaultNodeTitle(node.Kind, node.Number, node.Sandbox)
	}
}

func (bc *graphBuildContext) applySessionIdentity(node *WorkerNode, sandboxes []OverseerWorkSandbox, s *models.RunSession) {
	node.Recipe = s.Recipe
	node.Task = s.Task
	node.StartedAt = s.StartedAt
	bc.syncSandboxMetadataByName(node, sandboxes, s.Sandbox)
	if s.Engine != "" {
		node.Engine = s.Engine
	}
}

func applyQueuedIdentity(node *WorkerNode, qt *OverseerQueuedTask, includeRank bool) {
	node.Recipe = firstString(qt.Recipe, qt.Type)
	node.Priority = qt.Priority
	if includeRank {
		node.Rank = qt.Rank
	}
	if node.Bot == "" {
		node.Bot = qt.Assignee
	}
	if node.UpdatedAt == "" {
		node.UpdatedAt = qt.EnqueuedAt
	}
}

var recipeGroupLookup = map[string]string{
	"care":          "care",
	"care-ci":       "care",
	"care-comments": "care",
	"care-rebase":   "care",
	"care-iterate":  "care",
	"fix":           "fix",
	"fix-with-plan": "fix",
	"review":        "review",
	"plan":          "plan",
	"triage":        "triage",
	"fanout":        "fanout",
	"workflow":      "workflow",
	"agent":         "agent",
}

func resolveRecipeGroup(recipe string) string {
	if g, ok := recipeGroupLookup[recipe]; ok {
		return g
	}
	if recipe == "" {
		return "task"
	}
	return recipe
}

func defaultNodeTitle(kind string, number int, sandbox string) string {
	switch kind {
	case "agent":
		return sandbox
	case "pr":
		return fmt.Sprintf("PR #%d", number)
	default:
		return fmt.Sprintf("Issue #%d", number)
	}
}

// classifyPrimaryNodeState assigns live state and root-cause blocker metadata
// in strict priority order and reports whether firstIncoming was consumed.
func (bc *graphBuildContext) classifyPrimaryNodeState(
	node *WorkerNode,
	it OverseerWorkItem,
	primarySB *OverseerWorkSandbox,
	primaryDiag PodDiagnosis,
	activeSession, failedSession *models.RunSession,
	processingQ, firstIncoming *OverseerQueuedTask,
) (consumedFirstIncoming bool) {
	if primarySB != nil && applyInfraPodBlocker(node, primarySB.Name, primaryDiag) {
		return false
	}
	if sb, ok := findRequiresHumanSandbox(it.Sandboxes); ok {
		bc.syncSandboxMetadataByName(node, it.Sandboxes, sb.Name)
		node.State = "blocked"
		node.RequiresHuman = true
		node.BlockCategory = "requires_human"
		node.BlockLayer = "work"
		node.BlockDetail = sb.RequiresHuman
		return false
	}
	if f := it.Failure; f != nil && !isFailureSupersededByQueue(f, it.Queued) {
		node.State = "blocked"
		node.BlockCategory = "task_apply_failed"
		node.BlockLayer = "work"
		node.BlockDetail = firstString(f.Error, firstString(f.Recipe, f.Type)+" failed")
		return false
	}
	if it.Section == "attention" && failedSession != nil {
		node.State = "blocked"
		node.BlockCategory = "run_failed"
		node.BlockLayer = "work"
		node.BlockDetail = firstString(it.Reason, failedSession.Recipe+" failed")
		return false
	}
	if activeSession != nil || processingQ != nil {
		if primarySB != nil && primaryDiag.State == "starting" {
			node.State = "starting"
			node.BlockCategory = "pod_starting"
			node.BlockLayer = "infra"
			node.BlockDetail = firstString(primaryDiag.Reason, "Pod starting")
			return false
		}
		node.State = "active"
		return false
	}
	if firstIncoming != nil {
		bc.applyQueuedBlockState(node, firstIncoming.FileName)
		return true
	}
	if it.Cooldown != nil {
		node.State = "blocked"
		node.BlockCategory = "cooldown"
		node.BlockLayer = "work"
		what := "fix"
		if it.Cooldown.Workflow != "" {
			what = "workflow " + it.Cooldown.Workflow
		}
		node.BlockDetail = fmt.Sprintf("%s cooldown until %s", what, it.Cooldown.Until)
		return false
	}
	node.State = "paused"
	return false
}

func applyInfraPodBlocker(node *WorkerNode, sandboxName string, diag PodDiagnosis) bool {
	switch diag.State {
	case "unschedulable":
		node.State = "blocked"
		node.BlockCategory = "pod_unschedulable"
		node.BlockLayer = "infra"
		node.BlockDetail = firstString(diag.Message, diag.Reason, "Pod cannot be scheduled")
		return true
	case "evicted":
		node.State = "blocked"
		node.BlockCategory = "pod_evicted"
		node.BlockLayer = "infra"
		node.BlockDetail = firstString(diag.Message, sandboxName+"'s pod evicted")
		return true
	case "failed":
		node.State = "blocked"
		node.BlockCategory = "pod_failed"
		node.BlockLayer = "infra"
		node.BlockDetail = formatPodFailedDetail(diag.Reason, diag.Message, sandboxName)
		return true
	default:
		return false
	}
}

func formatPodFailedDetail(reason, message, sandboxName string) string {
	switch {
	case reason != "" && message != "":
		return reason + ": " + message
	case reason != "":
		return reason
	case message != "":
		return message
	default:
		return sandboxName + "'s pod failed"
	}
}

func findRequiresHumanSandbox(sandboxes []OverseerWorkSandbox) (OverseerWorkSandbox, bool) {
	for _, sb := range sandboxes {
		if sb.RequiresHuman != "" {
			return sb, true
		}
	}
	return OverseerWorkSandbox{}, false
}

func isFailureSupersededByQueue(f *OverseerFailure, queued []OverseerQueuedTask) bool {
	return slices.ContainsFunc(queued, func(qt OverseerQueuedTask) bool {
		if f.Recipe != "" && qt.Recipe != "" {
			return qt.Recipe == f.Recipe
		}
		return qt.Type == f.Type
	})
}

func (bc *graphBuildContext) buildExtraQueuedNode(
	it OverseerWorkItem,
	primary WorkerNode,
	qt OverseerQueuedTask,
) WorkerNode {
	rec := firstString(qt.Recipe, qt.Type, "task")
	bot := firstString(qt.Assignee, primary.Bot)
	node := WorkerNode{
		ID:        it.Key + ":queued:" + qt.FileName,
		Kind:      it.Kind,
		Number:    it.Number,
		PR:        it.PR,
		Title:     primary.Title,
		HTMLURL:   it.HTMLURL,
		PRURL:     it.PRURL,
		Sandbox:   primary.Sandbox,
		Recipe:    rec,
		Group:     resolveRecipeGroup(rec),
		Bot:       bot,
		Role:      bc.botToRole[strings.ToLower(bot)],
		Engine:    firstString(primary.Engine, "gemini"),
		Priority:  qt.Priority,
		Rank:      qt.Rank,
		UpdatedAt: firstString(qt.EnqueuedAt, it.UpdatedAt),
	}
	bc.applyQueuedBlockState(&node, qt.FileName)
	return node
}

func (bc *graphBuildContext) applyQueuedBlockState(node *WorkerNode, fileName string) {
	if node.Sandbox != "" && bc.activeLeases != nil {
		if holder, ok := bc.activeLeases[node.Sandbox]; ok && holder != "" && holder != fileName {
			node.State = "blocked"
			node.BlockCategory = "sandbox_busy"
			node.BlockLayer = "work"
			node.BlockDetail = fmt.Sprintf("Sandbox %s leased by %s", node.Sandbox, holder)
			return
		}
	}
	if skip := bc.blockedTasks[fileName]; skip != "" && applyDispatcherSkipReason(node, skip) {
		return
	}
	if bc.drainMode {
		node.State = "blocked"
		node.BlockCategory = "drain_upgrade"
		node.BlockLayer = "fleet"
		node.BlockDetail = "Overseer is draining / in upgrade mode"
		return
	}
	if bc.backoffActive {
		node.State = "blocked"
		node.BlockCategory = "engine_backoff"
		node.BlockLayer = "fleet"
		node.BlockDetail = fmt.Sprintf("Engine capacity backoff until %s UTC", bc.backoffUntil.UTC().Format(time.TimeOnly))
		return
	}
	if bc.capacityFull {
		node.State = "blocked"
		node.BlockCategory = "capacity_full"
		node.BlockLayer = "fleet"
		node.BlockDetail = "Max concurrent worker slots reached"
		return
	}
	if bc.cycleHalted == "max-actions" {
		node.State = "queued"
		node.BlockCategory = "max_actions"
		node.BlockLayer = "fleet"
		node.BlockDetail = "Deferred by per-cycle max-actions cap"
		return
	}
	node.State = "queued"
}

func applyDispatcherSkipReason(node *WorkerNode, skip string) bool {
	switch {
	case strings.HasPrefix(skip, "sandbox-busy:"):
		target := strings.TrimPrefix(skip, "sandbox-busy:")
		node.State = "blocked"
		node.BlockCategory = "sandbox_busy"
		node.BlockLayer = "work"
		if target != "" {
			node.BlockDetail = fmt.Sprintf("Sandbox %s busy with another task", target)
		} else {
			node.BlockDetail = "Sandbox busy with another task"
		}
		return true
	case strings.HasPrefix(skip, "pod-busy:"):
		target := strings.TrimPrefix(skip, "pod-busy:")
		node.State = "blocked"
		node.BlockCategory = "sandbox_busy"
		node.BlockLayer = "work"
		if target != "" {
			node.BlockDetail = fmt.Sprintf("Pod %s currently running another task", target)
		} else {
			node.BlockDetail = "Pod currently running another task"
		}
		return true
	case strings.HasPrefix(skip, "probe-error:"):
		target := strings.TrimPrefix(skip, "probe-error:")
		node.State = "blocked"
		node.BlockCategory = "dispatcher_error"
		node.BlockLayer = "infra"
		if target != "" {
			node.BlockDetail = fmt.Sprintf("Failed to probe sandbox %s status", target)
		} else {
			node.BlockDetail = "Failed to probe sandbox status"
		}
		return true
	case skip == "start-error":
		node.State = "blocked"
		node.BlockCategory = "dispatcher_error"
		node.BlockLayer = "work"
		node.BlockDetail = "Dispatcher failed to start queued task"
		return true
	default:
		return false
	}
}

func (bc *graphBuildContext) buildUnattachedChoreNodes(q *QueueResponse, workItems []OverseerWorkItem) []WorkerNode {
	if q == nil {
		return nil
	}
	activeAgentNames := collectActiveAgentIdentifiers(workItems)
	type queueBatch struct {
		state string
		tasks []QueueTaskItem
	}
	batches := []queueBatch{
		{state: "processing", tasks: q.Processing},
		{state: "incoming", tasks: q.Incoming},
	}

	var nodes []WorkerNode
	for _, batch := range batches {
		for _, t := range batch.tasks {
			if t.Number > 0 || hasGitHubItemURL(t.URL) {
				continue
			}
			// Avoid double-counting an active chore that already has a live
			// "agent" sandbox row in workItems.
			if batch.state == "processing" && matchesActiveAgent(t, activeAgentNames) {
				continue
			}
			rec := firstString(t.Recipe, choreRecipeFromType(t.Type), "agent")
			wn := WorkerNode{
				ID:        "chore-" + t.FileName,
				Kind:      "chore",
				Title:     firstString(t.Rule, t.FileName),
				HTMLURL:   t.URL,
				Recipe:    rec,
				Group:     resolveRecipeGroup(rec),
				Bot:       t.Assignee,
				Role:      bc.botToRole[strings.ToLower(t.Assignee)],
				Engine:    "gemini",
				Priority:  t.Priority,
				Rank:      t.Rank,
				StartedAt: t.StartedAt,
				UpdatedAt: firstString(t.StartedAt, t.EnqueuedAt, t.CreatedAt),
			}
			if batch.state == "processing" {
				wn.State = "active"
			} else {
				bc.applyQueuedBlockState(&wn, t.FileName)
			}
			nodes = append(nodes, wn)
		}
	}
	return nodes
}

func collectActiveAgentIdentifiers(workItems []OverseerWorkItem) map[string]bool {
	ids := make(map[string]bool)
	for _, it := range workItems {
		if it.Kind != "agent" {
			continue
		}
		for _, sb := range it.Sandboxes {
			if sb.Pod == "running" || sb.Pod == "starting" {
				ids[strings.ToLower(sb.Name)] = true
			}
		}
		for _, s := range it.Sessions {
			if s.Status == "running" && s.Sandbox != "" {
				ids[strings.ToLower(s.Sandbox)] = true
			}
		}
	}
	return ids
}

func matchesActiveAgent(t QueueTaskItem, activeAgents map[string]bool) bool {
	if len(activeAgents) == 0 {
		return false
	}
	rule := strings.ToLower(strings.TrimSpace(t.Rule))
	base := strings.ToLower(strings.TrimSuffix(t.FileName, ".yaml"))
	for sb := range activeAgents {
		if rule != "" && (sb == rule || strings.Contains(sb, rule)) {
			return true
		}
		if base != "" && strings.Contains(base, sb) {
			return true
		}
	}
	return false
}

func hasGitHubItemURL(htmlURL string) bool {
	parts := strings.Split(strings.Trim(htmlURL, "/"), "/")
	if len(parts) < 2 {
		return false
	}
	if _, err := strconv.Atoi(parts[len(parts)-1]); err != nil {
		return false
	}
	kind := parts[len(parts)-2]
	return kind == "issues" || kind == "pull"
}

func choreRecipeFromType(taskType string) string {
	switch taskType {
	case "issue-fix":
		return "fix"
	case "pr-investigate":
		return "care-ci"
	case "pr-comments":
		return "care-comments"
	case "pr-iterate":
		return "care-rebase"
	case "pr-review":
		return "review"
	case "agent-chore":
		return "agent"
	default:
		return ""
	}
}

func buildResourceHealth(
	roles map[string][]string,
	modes OverseerModesSummary,
	tokens *watchTokensStatus,
	ghLimits []GitHubRateLimitItem,
) OverseerResourceHealth {
	resources := OverseerResourceHealth{
		Roles:        roles,
		Modes:        modes,
		GitHubLimits: ghLimits,
	}
	if tokens != nil {
		resources.GeminiKeys = &GeminiKeysSummary{
			Total:         tokens.Total,
			Active:        tokens.Active,
			QuotaExceeded: tokens.QuotaExceeded,
			Suspended:     tokens.Suspended,
		}
	}
	return resources
}

func (b *workersGraphBuilder) selectTimeline(
	now time.Time,
	window string,
	maxPending int,
	workItems []OverseerWorkItem,
	q *QueueResponse,
	daemonTimeline *OverseerTimeline,
) OverseerTimeline {
	if daemonTimeline != nil && len(daemonTimeline.Points) > 0 {
		tl := *daemonTimeline
		if tl.MaxPending == 0 {
			tl.MaxPending = maxPending
		}
		return tl
	}
	return b.fallbackTimeline.build(now, window, maxPending, workItems, q)
}

const maxRecentDrops = 12

func extractQueueExtras(q *QueueResponse) ([]QueueDropItem, *QueueRules) {
	if q == nil {
		return nil, nil
	}
	var drops []QueueDropItem
	if len(q.Drops) > 0 {
		limit := min(len(q.Drops), maxRecentDrops)
		drops = append([]QueueDropItem(nil), q.Drops[:limit]...)
	}
	return drops, q.Rules
}

func sortWorkersDeterministically(workers []WorkerNode) {
	stateOrder := map[string]int{"blocked": 0, "active": 1, "starting": 2, "queued": 3, "paused": 4}
	sort.SliceStable(workers, func(i, j int) bool {
		si, sj := stateOrder[workers[i].State], stateOrder[workers[j].State]
		if si != sj {
			return si < sj
		}
		if workers[i].Rank != workers[j].Rank && (workers[i].Rank > 0 || workers[j].Rank > 0) {
			if workers[i].Rank == 0 {
				return false
			}
			if workers[j].Rank == 0 {
				return true
			}
			return workers[i].Rank < workers[j].Rank
		}
		if cmp := compareRFC3339Desc(workers[i].UpdatedAt, workers[j].UpdatedAt); cmp != 0 {
			return cmp < 0
		}
		return workers[i].ID < workers[j].ID
	})
}

func compareRFC3339Desc(a, b string) int {
	if a == b {
		return 0
	}
	ta, errA := time.Parse(time.RFC3339, a)
	tb, errB := time.Parse(time.RFC3339, b)
	if errA == nil && errB == nil {
		if ta.After(tb) {
			return -1
		}
		if ta.Before(tb) {
			return 1
		}
		return 0
	}
	if a > b {
		return -1
	}
	return 1
}

func firstString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Pure data, grouping, Sankey layout, selection, and filtering helpers for
// OverseerGraph. Zero DOM or React dependencies for fast deterministic testing.

export const OUTCOME_META = {
  running: { label: 'Running Smoothly', layer: 'ok', severity: 'ok', color: '#2da44e', order: 0 },
  ready_queued: { label: 'Ready in Queue', layer: 'queue', severity: 'info', color: '#6a737d', order: 1 },
  pod_unschedulable: { label: 'Pod Unschedulable', layer: 'infra', severity: 'critical', color: '#d73a49', order: 2 },
  pod_evicted: { label: 'Pod Evicted', layer: 'infra', severity: 'critical', color: '#d73a49', order: 3 },
  pod_failed: { label: 'Pod Failed / OOM', layer: 'infra', severity: 'critical', color: '#d73a49', order: 4 },
  requires_human: { label: 'Requires Human', layer: 'work', severity: 'critical', color: '#cf222e', order: 5 },
  task_apply_failed: { label: 'Task / Apply Failed', layer: 'work', severity: 'critical', color: '#e11d48', order: 6 },
  run_failed: { label: 'Agent Run Failed', layer: 'work', severity: 'warning', color: '#d97706', order: 7 },
  engine_backoff: { label: 'Engine Backoff (429/503)', layer: 'fleet', severity: 'critical', color: '#e36209', order: 8 },
  drain_upgrade: { label: 'Drain / Upgrade Mode', layer: 'fleet', severity: 'warning', color: '#bf8700', order: 9 },
  capacity_full: { label: 'Concurrency Cap Full', layer: 'fleet', severity: 'warning', color: '#d97706', order: 10 },
  dispatcher_error: { label: 'Dispatcher Probe / Start Error', layer: 'infra', severity: 'warning', color: '#d97706', order: 11 },
  sandbox_busy: { label: 'Sandbox Busy (Lock)', layer: 'work', severity: 'warning', color: '#b08800', order: 12 },
  cooldown: { label: 'Waiting on Cooldown', layer: 'work', severity: 'info', color: '#8250df', order: 13 },
  pod_starting: { label: 'Pod Starting', layer: 'infra', severity: 'info', color: '#0969da', order: 14 },
  max_actions: { label: 'Per-Cycle Action Cap', layer: 'fleet', severity: 'info', color: '#6e7781', order: 15 },
  paused: { label: 'Idle / Paused', layer: 'idle', severity: 'idle', color: '#8b949e', order: 99 },
};

export const SEVERITY_COLOR = {
  critical: '#d73a49',
  warning: '#d97706',
  info: '#0969da',
  ok: '#2da44e',
  idle: '#8b949e',
};

export const LAYER_BADGE = {
  infra: { text: 'INFRA', color: '#d73a49', bg: 'rgba(215, 58, 73, 0.14)' },
  fleet: { text: 'FLEET', color: '#d97706', bg: 'rgba(217, 119, 6, 0.15)' },
  work: { text: 'WORK', color: '#8250df', bg: 'rgba(130, 80, 223, 0.14)' },
};

export const safeHref = (url) => {
  if (!url || typeof url !== 'string') return '';
  try {
    const parsed = new URL(url);
    if (parsed.protocol === 'https:' || parsed.protocol === 'http:') {
      return url;
    }
  } catch (e) {
    return '';
  }
  return '';
};

const RECIPE_LABELS = {
  fix: 'Fix',
  'fix-with-plan': 'Implement Plan',
  'care-ci': 'Care · CI',
  'care-comments': 'Care · Comments',
  'care-rebase': 'Care · Rebase',
  'care-iterate': 'Care · Iterate',
  care: 'Care',
  review: 'Review',
  plan: 'Plan',
  triage: 'Triage',
  fanout: 'Fan out',
  workflow: 'Workflow',
  agent: 'Agent / Chore',
};

export const humanizeRecipe = (r) => {
  if (!r) return 'Task';
  if (Object.prototype.hasOwnProperty.call(RECIPE_LABELS, r)) return RECIPE_LABELS[r];
  return r.replace(/[-_]+/g, ' ').replace(/^\w/, c => c.toUpperCase());
};

export function groupKeyForWorker(worker, groupBy) {
  if (groupBy === 'bot') {
    if (worker.bot) {
      return { key: worker.bot, label: worker.bot, sublabel: worker.role || '' };
    }
    return { key: 'unassigned', label: 'Unassigned / Pending', sublabel: '' };
  }
  if (groupBy === 'engine') {
    if (worker.engine) {
      return { key: worker.engine, label: worker.engine.charAt(0).toUpperCase() + worker.engine.slice(1), sublabel: '' };
    }
    return { key: 'unknown', label: 'Unknown / Pending', sublabel: '' };
  }
  const rec = worker.recipe || worker.group || 'task';
  return { key: rec, label: humanizeRecipe(rec), sublabel: '' };
}

export function outcomeKeyForWorker(worker) {
  if (worker.state === 'active') return 'running';
  if (worker.state === 'starting') return worker.blockCategory || 'pod_starting';
  if (worker.state === 'queued') return worker.blockCategory || 'ready_queued';
  if (worker.state === 'paused') return 'paused';
  return worker.blockCategory || 'run_failed';
}

const FLOW_WIDTH = 980;
const FLOW_TOP_PAD = 36;
const FLOW_BOTTOM_PAD = 20;
const FLOW_NODE_GAP = 12;
const FLOW_MIN_NODE_H = 30;
const FLOW_MAX_NODE_H = 96;
const FLOW_UNIT_PX = 12;
const FLOW_COL_X = [16, 372, 728];
const FLOW_COL_W = [220, 236, 236];

// buildFlowModel computes a deterministic 3-column Sankey layout
// (Intake State -> Work Grouping -> Execution Outcome / Blocker) in SVG units.
export function buildFlowModel(data, { groupBy = 'recipe', includePaused = false } = {}) {
  const allWorkers = (data && data.workers) || [];
  const visible = includePaused ? allWorkers : allWorkers.filter(w => w.state !== 'paused');

  const { intakeMap, groupMap, outcomeMap, leftEdgeMap, rightEdgeMap } = collectFlowGraph(data, visible, groupBy);
  assignGroupNodeColors(groupMap);
  const [col0, col1, col2] = sortFlowColumns(intakeMap, groupMap, outcomeMap);

  const maxY = Math.max(layoutFlowColumn(col0, 0), layoutFlowColumn(col1, 1), layoutFlowColumn(col2, 2), 200);
  const nodeById = new Map();
  [...col0, ...col1, ...col2].forEach(n => nodeById.set(n.id, n));

  const leftEdges = buildFlowRibbons(leftEdgeMap, nodeById);
  const rightEdges = buildFlowRibbons(rightEdgeMap, nodeById);

  return {
    width: FLOW_WIDTH,
    height: maxY + FLOW_BOTTOM_PAD,
    visibleCount: visible.length,
    columns: [col0, col1, col2],
    nodes: [...col0, ...col1, ...col2],
    edges: [...leftEdges, ...rightEdges],
  };
}

const INTAKE_META = {
  active: { label: 'Active Workers', color: '#0969da', order: 0 },
  starting: { label: 'Starting Pods', color: '#3b82f6', order: 1 },
  queued: { label: 'Queued Tasks', color: '#6e7781', order: 2 },
  blocked: { label: 'Blocked / Attention', color: '#d73a49', order: 3 },
  paused: { label: 'Idle / Paused', color: '#8b949e', order: 4 },
};

function collectFlowGraph(data, visible, groupBy) {
  const intakeMap = new Map();
  const groupMap = new Map();
  const outcomeMap = new Map();
  const leftEdgeMap = new Map();
  const rightEdgeMap = new Map();

  if (groupBy === 'bot' && data && data.resources && data.resources.roles) {
    Object.entries(data.resources.roles).forEach(([role, users]) => {
      (users || []).forEach(bot => {
        ensureFlowNode(groupMap, `group:${bot}`, {
          col: 1, rawKey: bot, label: bot, sublabel: role, color: '#0969da', idleSeed: true,
        });
      });
    });
  }

  visible.forEach(w => {
    const intakeKey = w.state || 'queued';
    const im = INTAKE_META[intakeKey] || INTAKE_META.queued;
    const intakeId = `intake:${intakeKey}`;
    const intakeNode = ensureFlowNode(intakeMap, intakeId, {
      col: 0, rawKey: intakeKey, label: im.label, color: im.color, order: im.order,
    });
    intakeNode.count++;
    intakeNode.itemIds.push(w.id);

    const gk = groupKeyForWorker(w, groupBy);
    const groupId = `group:${gk.key}`;
    const groupNode = ensureFlowNode(groupMap, groupId, {
      col: 1, rawKey: gk.key, label: gk.label, sublabel: gk.sublabel, color: '#0969da', idleSeed: false,
    });
    groupNode.count++;
    groupNode.itemIds.push(w.id);
    groupNode.idleSeed = false;
    if (w.state === 'blocked') groupNode.blockedCount++;
    if (w.state === 'active' || w.state === 'starting') groupNode.activeCount++;

    const outKey = outcomeKeyForWorker(w);
    const om = OUTCOME_META[outKey] || { label: outKey, layer: w.blockLayer || 'work', severity: 'warning', color: '#d97706', order: 50 };
    const outcomeId = `outcome:${outKey}`;
    const outcomeNode = ensureFlowNode(outcomeMap, outcomeId, {
      col: 2, rawKey: outKey, label: om.label, layer: om.layer, severity: om.severity, color: om.color, order: om.order,
    });
    outcomeNode.count++;
    outcomeNode.itemIds.push(w.id);

    recordFlowEdge(leftEdgeMap, intakeId, groupId, im.color, w.id);
    recordFlowEdge(rightEdgeMap, groupId, outcomeId, om.color, w.id);
  });

  return { intakeMap, groupMap, outcomeMap, leftEdgeMap, rightEdgeMap };
}

function ensureFlowNode(map, id, defaults) {
  let n = map.get(id);
  if (!n) {
    n = { id, count: 0, itemIds: [], blockedCount: 0, activeCount: 0, ...defaults };
    map.set(id, n);
  }
  return n;
}

function recordFlowEdge(edgeMap, from, to, color, itemId) {
  const id = `${from}->${to}`;
  let edge = edgeMap.get(id);
  if (!edge) {
    edge = { id, from, to, count: 0, itemIds: [], color };
    edgeMap.set(id, edge);
  }
  edge.count++;
  edge.itemIds.push(itemId);
}

function assignGroupNodeColors(groupMap) {
  groupMap.forEach(n => {
    if (n.count === 0) n.color = '#8b949e';
    else if (n.blockedCount > 0 && n.activeCount === 0) n.color = '#d73a49';
    else if (n.blockedCount > 0) n.color = '#d97706';
    else if (n.activeCount > 0) n.color = '#0969da';
    else n.color = '#6e7781';
  });
}

function sortFlowColumns(intakeMap, groupMap, outcomeMap) {
  const col0 = Array.from(intakeMap.values()).sort((a, b) => a.order - b.order);
  const col1 = Array.from(groupMap.values()).sort((a, b) => (b.count - a.count) || a.label.localeCompare(b.label));
  const col2 = Array.from(outcomeMap.values()).sort((a, b) => {
    if (a.rawKey === 'running') return -1;
    if (b.rawKey === 'running') return 1;
    if (a.rawKey === 'paused') return 1;
    if (b.rawKey === 'paused') return -1;
    if (b.count !== a.count) return b.count - a.count;
    return a.order - b.order;
  });
  return [col0, col1, col2];
}

function layoutFlowColumn(nodes, colIdx) {
  let y = FLOW_TOP_PAD;
  nodes.forEach(n => {
    const h = Math.max(FLOW_MIN_NODE_H, Math.min(FLOW_MAX_NODE_H, FLOW_MIN_NODE_H + Math.max(0, n.count - 1) * FLOW_UNIT_PX));
    n.x = FLOW_COL_X[colIdx];
    n.y = y;
    n.w = FLOW_COL_W[colIdx];
    n.h = h;
    n.outOffset = 0;
    n.inOffset = 0;
    y += h + FLOW_NODE_GAP;
  });
  return y;
}

const RIBBON_PAD = 4;
const RIBBON_MIN_PX = 3;

function buildFlowRibbons(edgeMap, nodeById) {
  const edges = Array.from(edgeMap.values()).sort((a, b) => {
    const fa = nodeById.get(a.from);
    const fb = nodeById.get(b.from);
    if (fa.y !== fb.y) return fa.y - fb.y;
    return nodeById.get(a.to).y - nodeById.get(b.to).y;
  });

  const outHeights = computeFittedRibbonHeights(edges, e => e.from, nodeById);
  const inHeights = computeFittedRibbonHeights(edges, e => e.to, nodeById);

  return edges.map(e => {
    const src = nodeById.get(e.from);
    const dst = nodeById.get(e.to);
    const srcH = outHeights.get(e.id);
    const dstH = inHeights.get(e.id);

    const srcMaxY = src.y + src.h - RIBBON_PAD;
    const y0t = Math.min(srcMaxY, src.y + RIBBON_PAD + src.outOffset);
    const y0b = Math.min(srcMaxY, Math.max(y0t, y0t + srcH));
    src.outOffset += srcH;

    const dstMaxY = dst.y + dst.h - RIBBON_PAD;
    const y1t = Math.min(dstMaxY, dst.y + RIBBON_PAD + dst.inOffset);
    const y1b = Math.min(dstMaxY, Math.max(y1t, y1t + dstH));
    dst.inOffset += dstH;

    const x0 = src.x + src.w;
    const x1 = dst.x;
    const mx = (x0 + x1) / 2;
    const path = `M ${x0} ${y0t} C ${mx} ${y0t}, ${mx} ${y1t}, ${x1} ${y1t} L ${x1} ${y1b} C ${mx} ${y1b}, ${mx} ${y0b}, ${x0} ${y0b} Z`;
    return { ...e, srcLabel: src.label, dstLabel: dst.label, path };
  });
}

// computeFittedRibbonHeights computes proportional band heights with a minimum
// thickness, scaling down uniformly whenever many edges would otherwise overflow
// a node's vertical span.
function computeFittedRibbonHeights(edges, keyOf, nodeById) {
  const byNode = new Map();
  edges.forEach(e => {
    const k = keyOf(e);
    if (!byNode.has(k)) byNode.set(k, []);
    byNode.get(k).push(e);
  });

  const result = new Map();
  byNode.forEach((group, nodeId) => {
    const node = nodeById.get(nodeId);
    const avail = Math.max(8, node.h - RIBBON_PAD * 2);
    const totalCount = Math.max(1, group.reduce((acc, e) => acc + e.count, 0));
    const raw = group.map(e => Math.max(RIBBON_MIN_PX, (e.count / totalCount) * avail));
    const sum = raw.reduce((acc, h) => acc + h, 0);
    const scale = sum > avail ? avail / sum : 1;
    group.forEach((e, idx) => result.set(e.id, raw[idx] * scale));
  });
  return result;
}

// resolveSelection dynamically maps a stable selection handle onto the current
// poll's worker IDs and label so 10-second refreshes never show stale data.
export function resolveSelection(selection, flowModel, data) {
  if (!selection) return { ids: null, label: '' };
  if (selection.kind === 'node') {
    const node = flowModel.nodes.find(n => n.id === selection.id);
    return { ids: node ? new Set(node.itemIds) : new Set(), label: node ? node.label : selection.label };
  }
  if (selection.kind === 'edge') {
    const edge = flowModel.edges.find(e => e.id === selection.id);
    return {
      ids: edge ? new Set(edge.itemIds) : new Set(),
      label: edge ? `${edge.srcLabel} → ${edge.dstLabel}` : selection.label,
    };
  }
  if (selection.kind === 'reason') {
    const reasons = (data && data.topReasons) || [];
    const match = reasons.find(r => r.category === selection.category && r.reason === selection.reason);
    return { ids: match ? new Set(match.itemIds || []) : new Set(), label: match ? match.reason : selection.label };
  }
  return { ids: null, label: '' };
}

export function resolveSelectionIds(selection, flowModel, data) {
  return resolveSelection(selection, flowModel, data).ids;
}

export function countInspectorTabs(workers) {
  const list = workers || [];
  let blocked = 0;
  let active = 0;
  let queued = 0;
  list.forEach(w => {
    if (w.state === 'blocked') blocked++;
    else if (w.state === 'active' || w.state === 'starting') active++;
    else if (w.state === 'queued') queued++;
  });
  return { blocked, active, queued, all: list.length };
}

export function filterWorkers(workers, { selectionIds = null, tab = 'blocked', search = '' } = {}) {
  let list = workers || [];
  if (selectionIds !== null) {
    list = list.filter(w => selectionIds.has(w.id));
  } else if (tab === 'blocked') {
    list = list.filter(w => w.state === 'blocked');
  } else if (tab === 'active') {
    list = list.filter(w => w.state === 'active' || w.state === 'starting');
  } else if (tab === 'queued') {
    list = list.filter(w => w.state === 'queued');
  }

  const needle = search.trim().toLowerCase();
  if (!needle) return list;
  return list.filter(w => {
    const hay = [
      w.id, String(w.number || ''), String(w.pr || ''), w.title || '', w.sandbox || '',
      w.recipe || '', w.bot || '', w.role || '', w.engine || '', w.blockCategory || '',
      w.blockDetail || '', w.podReason || '', w.podMessage || '',
    ].join(' ').toLowerCase();
    return hay.includes(needle);
  });
}

export function formatBucketLabel(iso, windowKey) {
  const d = new Date(iso);
  if (isNaN(d.getTime())) return iso;
  if (windowKey === '7d') {
    return d.toLocaleDateString([], { month: 'short', day: 'numeric' }) + ' ' + d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  }
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}

export function formatUntil(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return iso;
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}

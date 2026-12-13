import React, { useState, useEffect, useCallback, useMemo } from 'react';
import agentSandboxIcon from './agent-sandbox-icon.svg';
import Chip from './Chip';
import SessionSlideOver from './SessionSlideOver';
import SandboxCard from './SandboxCard';
import { EngineIcon, SessionMark, RUN_STYLE, ageOf } from './WorkBits';

// OverseerGraph: visual control center for an Overseer's worker fleet,
// what each worker is running, and where / why workers or tasks are blocked
// (GET /api/overseers/<name>/workers-graph).
//
// Built with pure React + responsive SVG (no third-party chart dependencies)
// so it adapts cleanly to Light, Dark, and Grain themes via CSS variables.

const POLL_MS = 10000;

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

const humanizeRecipe = (r) => {
  if (!r) return 'Task';
  if (Object.prototype.hasOwnProperty.call(RECIPE_LABELS, r)) return RECIPE_LABELS[r];
  return r.replace(/[-_]+/g, ' ').replace(/^\w/, c => c.toUpperCase());
};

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
  sandbox_busy: { label: 'Sandbox Busy (Lock)', layer: 'work', severity: 'warning', color: '#b08800', order: 11 },
  cooldown: { label: 'Waiting on Cooldown', layer: 'work', severity: 'info', color: '#8250df', order: 12 },
  pod_starting: { label: 'Pod Starting', layer: 'infra', severity: 'info', color: '#0969da', order: 13 },
  max_actions: { label: 'Per-Cycle Action Cap', layer: 'fleet', severity: 'info', color: '#6e7781', order: 14 },
  paused: { label: 'Idle / Paused', layer: 'idle', severity: 'idle', color: '#8b949e', order: 99 },
};

const INTAKE_META = {
  active: { label: 'Active Workers', color: '#0969da', order: 0 },
  starting: { label: 'Starting Pods', color: '#3b82f6', order: 1 },
  queued: { label: 'Queued Tasks', color: '#6e7781', order: 2 },
  blocked: { label: 'Blocked / Attention', color: '#d73a49', order: 3 },
  paused: { label: 'Idle / Paused', color: '#8b949e', order: 4 },
};

const SEVERITY_COLOR = {
  critical: '#d73a49',
  warning: '#d97706',
  info: '#0969da',
  ok: '#2da44e',
  idle: '#8b949e',
};

const LAYER_BADGE = {
  infra: { text: 'INFRA', color: '#d73a49', bg: 'rgba(215, 58, 73, 0.14)' },
  fleet: { text: 'FLEET', color: '#d97706', bg: 'rgba(217, 119, 6, 0.15)' },
  work: { text: 'WORK', color: '#8250df', bg: 'rgba(130, 80, 223, 0.14)' },
};

export function groupKeyForWorker(worker, groupBy) {
  if (groupBy === 'bot') {
    if (worker.bot) {
      return {
        key: worker.bot,
        label: worker.bot,
        sublabel: worker.role || '',
      };
    }
    return { key: 'unassigned', label: 'Unassigned / Pending', sublabel: '' };
  }
  if (groupBy === 'engine') {
    const eng = worker.engine || 'gemini';
    return { key: eng, label: eng.charAt(0).toUpperCase() + eng.slice(1), sublabel: '' };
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

// buildFlowModel computes a deterministic 3-column Sankey layout
// (Intake State -> Work Grouping -> Execution Outcome / Blocker) in SVG units.
export function buildFlowModel(data, { groupBy = 'recipe', includePaused = false } = {}) {
  const allWorkers = (data && data.workers) || [];
  const visible = includePaused ? allWorkers : allWorkers.filter(w => w.state !== 'paused');

  const intakeMap = new Map();
  const groupMap = new Map();
  const outcomeMap = new Map();
  const leftEdgeMap = new Map();
  const rightEdgeMap = new Map();

  const ensureNode = (map, id, defaults) => {
    let n = map.get(id);
    if (!n) {
      n = { id, count: 0, itemIds: [], blockedCount: 0, activeCount: 0, ...defaults };
      map.set(id, n);
    }
    return n;
  };

  // Pre-seed configured bots when grouping by bot so idle pool capacity is visible.
  if (groupBy === 'bot' && data && data.resources && data.resources.roles) {
    Object.entries(data.resources.roles).forEach(([role, users]) => {
      (users || []).forEach(bot => {
        ensureNode(groupMap, `group:${bot}`, {
          col: 1,
          rawKey: bot,
          label: bot,
          sublabel: role,
          color: '#0969da',
          idleSeed: true,
        });
      });
    });
  }

  visible.forEach(w => {
    const intakeKey = w.state || 'queued';
    const im = INTAKE_META[intakeKey] || INTAKE_META.queued;
    const intakeId = `intake:${intakeKey}`;
    const intakeNode = ensureNode(intakeMap, intakeId, {
      col: 0,
      rawKey: intakeKey,
      label: im.label,
      color: im.color,
      order: im.order,
    });
    intakeNode.count++;
    intakeNode.itemIds.push(w.id);

    const gk = groupKeyForWorker(w, groupBy);
    const groupId = `group:${gk.key}`;
    const groupNode = ensureNode(groupMap, groupId, {
      col: 1,
      rawKey: gk.key,
      label: gk.label,
      sublabel: gk.sublabel,
      color: '#0969da',
      idleSeed: false,
    });
    groupNode.count++;
    groupNode.itemIds.push(w.id);
    groupNode.idleSeed = false;
    if (w.state === 'blocked') groupNode.blockedCount++;
    if (w.state === 'active' || w.state === 'starting') groupNode.activeCount++;

    const outKey = outcomeKeyForWorker(w);
    const om = OUTCOME_META[outKey] || { label: outKey, layer: w.blockLayer || 'work', severity: 'warning', color: '#d97706', order: 50 };
    const outcomeId = `outcome:${outKey}`;
    const outcomeNode = ensureNode(outcomeMap, outcomeId, {
      col: 2,
      rawKey: outKey,
      label: om.label,
      layer: om.layer,
      severity: om.severity,
      color: om.color,
      order: om.order,
    });
    outcomeNode.count++;
    outcomeNode.itemIds.push(w.id);

    const lk = `${intakeId}->${groupId}`;
    let le = leftEdgeMap.get(lk);
    if (!le) {
      le = { id: lk, from: intakeId, to: groupId, count: 0, itemIds: [], color: im.color };
      leftEdgeMap.set(lk, le);
    }
    le.count++;
    le.itemIds.push(w.id);

    const rk = `${groupId}->${outcomeId}`;
    let re = rightEdgeMap.get(rk);
    if (!re) {
      re = { id: rk, from: groupId, to: outcomeId, count: 0, itemIds: [], color: om.color };
      rightEdgeMap.set(rk, re);
    }
    re.count++;
    re.itemIds.push(w.id);
  });

  // Color middle group nodes semantically based on whether they are mostly blocked, active, or queued.
  groupMap.forEach(n => {
    if (n.count === 0) {
      n.color = '#8b949e';
    } else if (n.blockedCount > 0 && n.activeCount === 0) {
      n.color = '#d73a49';
    } else if (n.blockedCount > 0) {
      n.color = '#d97706';
    } else if (n.activeCount > 0) {
      n.color = '#0969da';
    } else {
      n.color = '#6e7781';
    }
  });

  const col0 = Array.from(intakeMap.values()).sort((a, b) => a.order - b.order);
  const col1 = Array.from(groupMap.values()).sort((a, b) => (b.count - a.count) || a.label.localeCompare(b.label));
  const col2 = Array.from(outcomeMap.values()).sort((a, b) => {
    // Keep Running Smoothly first, then sort blockers by count descending, then catalog order.
    if (a.rawKey === 'running') return -1;
    if (b.rawKey === 'running') return 1;
    if (a.rawKey === 'paused') return 1;
    if (b.rawKey === 'paused') return -1;
    if (b.count !== a.count) return b.count - a.count;
    return a.order - b.order;
  });

  const width = 980;
  const topPad = 36;
  const bottomPad = 20;
  const nodeGap = 12;
  const minNodeH = 30;
  const unitPx = 12;
  const colX = [16, 372, 728];
  const colW = [220, 236, 236];

  const layoutColumn = (nodes, colIdx) => {
    let y = topPad;
    nodes.forEach(n => {
      const h = Math.max(minNodeH, Math.min(96, minNodeH + Math.max(0, n.count - 1) * unitPx));
      n.x = colX[colIdx];
      n.y = y;
      n.w = colW[colIdx];
      n.h = h;
      n.outOffset = 0;
      n.inOffset = 0;
      y += h + nodeGap;
    });
    return y;
  };

  const maxY = Math.max(layoutColumn(col0, 0), layoutColumn(col1, 1), layoutColumn(col2, 2), 200);
  const height = maxY + bottomPad;

  const nodeById = new Map();
  [...col0, ...col1, ...col2].forEach(n => nodeById.set(n.id, n));

  const buildRibbons = (edgeMap) => {
    const edges = Array.from(edgeMap.values());
    // Order edges by source y then target y to minimize crossings.
    edges.sort((a, b) => {
      const fa = nodeById.get(a.from);
      const fb = nodeById.get(b.from);
      if (fa.y !== fb.y) return fa.y - fb.y;
      const ta = nodeById.get(a.to);
      const tb = nodeById.get(b.to);
      return ta.y - tb.y;
    });

    // Calculate proportional band heights clamped inside node height.
    const outTotals = new Map();
    const inTotals = new Map();
    edges.forEach(e => {
      outTotals.set(e.from, (outTotals.get(e.from) || 0) + e.count);
      inTotals.set(e.to, (inTotals.get(e.to) || 0) + e.count);
    });

    return edges.map(e => {
      const src = nodeById.get(e.from);
      const dst = nodeById.get(e.to);
      const pad = 4;
      const srcAvail = Math.max(8, src.h - pad * 2);
      const dstAvail = Math.max(8, dst.h - pad * 2);
      const srcH = Math.max(3, (e.count / Math.max(1, outTotals.get(e.from))) * srcAvail);
      const dstH = Math.max(3, (e.count / Math.max(1, inTotals.get(e.to))) * dstAvail);

      const y0t = src.y + pad + src.outOffset;
      const y0b = Math.min(src.y + src.h - pad, y0t + srcH);
      src.outOffset += srcH;

      const y1t = dst.y + pad + dst.inOffset;
      const y1b = Math.min(dst.y + dst.h - pad, y1t + dstH);
      dst.inOffset += dstH;

      const x0 = src.x + src.w;
      const x1 = dst.x;
      const mx = (x0 + x1) / 2;
      const path = `M ${x0} ${y0t} C ${mx} ${y0t}, ${mx} ${y1t}, ${x1} ${y1t} L ${x1} ${y1b} C ${mx} ${y1b}, ${mx} ${y0b}, ${x0} ${y0b} Z`;
      return {
        ...e,
        srcLabel: src.label,
        dstLabel: dst.label,
        path,
      };
    });
  };

  const leftEdges = buildRibbons(leftEdgeMap);
  const rightEdges = buildRibbons(rightEdgeMap);

  return {
    width,
    height,
    visibleCount: visible.length,
    columns: [col0, col1, col2],
    nodes: [...col0, ...col1, ...col2],
    edges: [...leftEdges, ...rightEdges],
  };
}

export function filterWorkers(workers, { selectionIds = null, tab = 'blocked', search = '' } = {}) {
  let list = workers || [];
  if (selectionIds && selectionIds.size > 0) {
    list = list.filter(w => selectionIds.has(w.id));
  } else if (tab === 'blocked') {
    list = list.filter(w => w.state === 'blocked');
  } else if (tab === 'active') {
    list = list.filter(w => w.state === 'active' || w.state === 'starting');
  } else if (tab === 'queued') {
    list = list.filter(w => w.state === 'queued' || w.blockCategory === 'cooldown' || w.blockCategory === 'sandbox_busy' || w.blockCategory === 'capacity_full' || w.blockCategory === 'engine_backoff' || w.blockCategory === 'drain_upgrade');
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

function formatBucketLabel(iso, windowKey) {
  const d = new Date(iso);
  if (isNaN(d.getTime())) return iso;
  if (windowKey === '7d') {
    return d.toLocaleDateString([], { month: 'short', day: 'numeric' }) + ' ' + d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  }
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}

function formatUntil(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return iso;
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}

// WorkerFlowGraph renders the interactive 3-column SVG topology.
function WorkerFlowGraph({ model, groupBy, selection, onSelect }) {
  const [hoveredId, setHoveredId] = useState(null);

  const activeHighlight = useMemo(() => {
    const targetId = hoveredId || (selection && selection.id) || null;
    if (!targetId) return null;
    const node = model.nodes.find(n => n.id === targetId);
    if (node) return new Set(node.itemIds);
    const edge = model.edges.find(e => e.id === targetId);
    if (edge) return new Set(edge.itemIds);
    return null;
  }, [hoveredId, selection, model]);

  const isHighlighted = (itemIds, id) => {
    if (!activeHighlight) return true;
    if (hoveredId === id || (selection && selection.id === id)) return true;
    return itemIds.some(i => activeHighlight.has(i));
  };

  if (model.visibleCount === 0 && model.nodes.length === 0) {
    return (
      <div className="overseer-graph-empty">
        No active, queued, or blocked workers right now. Toggle <strong>Show idle / paused</strong> to inspect resting sandboxes.
      </div>
    );
  }

  const colTitles = [
    '1. Fleet State & Intake',
    groupBy === 'bot' ? '2. Working By Bot & Role' : groupBy === 'engine' ? '2. Working By Engine' : '2. Working By Recipe / Task',
    '3. Execution Outcome & Blockers',
  ];
  const colHeaderX = [16, 372, 728];

  const handleNodeKeyDown = (e, node) => {
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      onSelect({ id: node.id, label: node.label, itemIds: node.itemIds });
    } else if (e.key === 'Escape') {
      onSelect(null);
    }
  };

  return (
    <div className="overseer-graph-svg-wrap">
      <svg
        viewBox={`0 0 ${model.width} ${model.height}`}
        className="overseer-graph-svg"
        role="img"
        aria-label="Overseer workers flow and blockers graph"
      >
        {colTitles.map((title, idx) => (
          <text key={title} x={colHeaderX[idx]} y={20} className="overseer-graph-col-title">
            {title}
          </text>
        ))}

        {/* Flow ribbons */}
        <g>
          {model.edges.map(edge => {
            const lit = isHighlighted(edge.itemIds, edge.id);
            const selected = selection && selection.id === edge.id;
            return (
              <path
                key={edge.id}
                d={edge.path}
                fill={edge.color}
                fillOpacity={selected ? 0.58 : lit ? 0.34 : 0.08}
                stroke={selected ? edge.color : 'none'}
                strokeWidth={selected ? 1.5 : 0}
                className="overseer-graph-ribbon"
                data-testid={`edge-${edge.id}`}
                onMouseEnter={() => setHoveredId(edge.id)}
                onMouseLeave={() => setHoveredId(null)}
                onClick={() => onSelect({ id: edge.id, label: `${edge.srcLabel} → ${edge.dstLabel}`, itemIds: edge.itemIds })}
              >
                <title>{`${edge.srcLabel} → ${edge.dstLabel}: ${edge.count} item(s) — click to inspect`}</title>
              </path>
            );
          })}
        </g>

        {/* Nodes */}
        <g>
          {model.nodes.map(node => {
            const lit = isHighlighted(node.itemIds, node.id);
            const selected = selection && selection.id === node.id;
            const isIdleSeed = node.count === 0;
            const layerBadge = node.layer && LAYER_BADGE[node.layer];
            const labelMaxChars = layerBadge ? 20 : 25;
            const displayLabel = node.label.length > labelMaxChars ? `${node.label.slice(0, labelMaxChars - 1)}…` : node.label;
            return (
              <g
                key={node.id}
                role="button"
                tabIndex={0}
                aria-pressed={selected}
                data-testid={`node-${node.id}`}
                className="overseer-graph-node"
                style={{ opacity: lit ? (isIdleSeed ? 0.65 : 1) : 0.25 }}
                onMouseEnter={() => setHoveredId(node.id)}
                onMouseLeave={() => setHoveredId(null)}
                onClick={() => onSelect({ id: node.id, label: node.label, itemIds: node.itemIds })}
                onKeyDown={(e) => handleNodeKeyDown(e, node)}
              >
                <title>
                  {`${node.label}${node.sublabel ? ` (${node.sublabel})` : ''}: ${node.count} item(s)${layerBadge ? ` [${layerBadge.text}]` : ''} — click to filter`}
                </title>
                <rect
                  x={node.x}
                  y={node.y}
                  width={node.w}
                  height={node.h}
                  rx={6}
                  fill="var(--bg-card)"
                  stroke={selected ? node.color : 'var(--border-color)'}
                  strokeWidth={selected ? 2 : 1}
                  strokeDasharray={isIdleSeed ? '4 3' : undefined}
                />
                {/* Left color accent stripe */}
                <rect x={node.x} y={node.y} width={5} height={node.h} rx={2} fill={node.color} />

                <text x={node.x + 14} y={node.y + (node.sublabel ? node.h / 2 - 2 : node.h / 2 + 4)} className="overseer-graph-node-label">
                  {displayLabel}
                </text>
                {node.sublabel && (
                  <text x={node.x + 14} y={node.y + node.h / 2 + 12} className="overseer-graph-node-sublabel">
                    {node.sublabel}
                  </text>
                )}

                {layerBadge && (
                  <g transform={`translate(${node.x + node.w - 86}, ${node.y + node.h / 2 - 9})`}>
                    <rect width={42} height={18} rx={9} fill={layerBadge.bg} />
                    <text x={21} y={12} textAnchor="middle" fill={layerBadge.color} fontSize="9.5" fontWeight="700">
                      {layerBadge.text}
                    </text>
                  </g>
                )}

                {/* Count pill */}
                <g transform={`translate(${node.x + node.w - 38}, ${node.y + node.h / 2 - 10})`}>
                  <rect width={30} height={20} rx={10} fill={isIdleSeed ? 'var(--bg-secondary)' : node.color} fillOpacity={isIdleSeed ? 1 : 0.16} />
                  <text x={15} y={14} textAnchor="middle" fill={isIdleSeed ? 'var(--text-muted)' : node.color} fontSize="11.5" fontWeight="700">
                    {node.count}
                  </text>
                </g>
              </g>
            );
          })}
        </g>
      </svg>
    </div>
  );
}

// WorkerTimelineChart draws a synchronized dual-band SVG chart:
// upper band: active workers area + queued line + MaxPending cap;
// lower band: stacked completed / failed / 429-503 / dropped bars.
function WorkerTimelineChart({ timeline }) {
  const [hoverIdx, setHoverIdx] = useState(null);
  const points = (timeline && timeline.points) || [];

  if (!points.length) {
    return <div className="overseer-graph-empty">No timeline buckets recorded yet.</div>;
  }

  const W = 980;
  const padL = 42;
  const padR = 18;
  const plotW = W - padL - padR;

  const topY0 = 16;
  const topY1 = 126;
  const topH = topY1 - topY0;

  const botY0 = 152;
  const botY1 = 222;
  const botH = botY1 - botY0;

  const n = points.length;
  const stepX = plotW / Math.max(1, n);
  const xCenter = (i) => padL + i * stepX + stepX / 2;

  const maxPending = timeline.maxPending || 0;
  const dataMaxActive = Math.max(1, ...points.map(p => Math.max(p.active || 0, p.queued || 0)));
  const topScaleMax = Math.max(dataMaxActive, maxPending > 0 && maxPending <= dataMaxActive * 3 ? maxPending : dataMaxActive);
  const yTop = (v) => topY1 - (Math.min(v, topScaleMax) / Math.max(1, topScaleMax)) * topH;

  const maxBarTotal = Math.max(1, ...points.map(p => (p.completed || 0) + (p.failed || 0) + (p.engineUnavailable || 0) + (p.dropped || 0)));
  const hasQueued = points.some(p => (p.queued || 0) > 0);

  const activeLine = points.map((p, i) => `${i === 0 ? 'M' : 'L'} ${xCenter(i)} ${yTop(p.active || 0)}`).join(' ');
  const activeArea = `${activeLine} L ${xCenter(n - 1)} ${topY1} L ${xCenter(0)} ${topY1} Z`;
  const queuedLine = hasQueued ? points.map((p, i) => `${i === 0 ? 'M' : 'L'} ${xCenter(i)} ${yTop(p.queued || 0)}`).join(' ') : '';

  const barW = Math.max(4, Math.min(26, stepX * 0.62));
  const labelStride = Math.max(1, Math.ceil(n / 7));
  const hovered = hoverIdx !== null && points[hoverIdx] ? points[hoverIdx] : null;

  return (
    <div>
      <div className="overseer-graph-timeline-legend">
        <span><span className="dot" style={{ backgroundColor: '#0969da' }} /> Active Workers (peak)</span>
        {hasQueued && <span><span className="dot" style={{ backgroundColor: '#d97706' }} /> Queued Depth</span>}
        {maxPending > 0 && <span><span className="dash-sample" /> Capacity Cap ({maxPending})</span>}
        <span className="legend-sep">|</span>
        <span><span className="dot" style={{ backgroundColor: '#2da44e' }} /> Completed</span>
        <span><span className="dot" style={{ backgroundColor: '#d73a49' }} /> Failed</span>
        <span><span className="dot" style={{ backgroundColor: '#e36209' }} /> Engine 429/503</span>
        <span><span className="dot" style={{ backgroundColor: '#8b949e' }} /> Dropped</span>
      </div>

      <div className="overseer-graph-timeline-readout" aria-live="polite">
        {hovered ? (
          <>
            <strong>{formatBucketLabel(hovered.t, timeline.window)}</strong>
            <span>Active peak: <strong>{hovered.active || 0}</strong></span>
            {hasQueued && <span>Queued peak: <strong>{hovered.queued || 0}</strong></span>}
            <span style={{ color: '#2da44e' }}>Completed: <strong>{hovered.completed || 0}</strong></span>
            <span style={{ color: '#d73a49' }}>Failed: <strong>{hovered.failed || 0}</strong></span>
            <span style={{ color: '#e36209' }}>429/503: <strong>{hovered.engineUnavailable || 0}</strong></span>
            <span style={{ color: 'var(--text-secondary)' }}>Dropped: <strong>{hovered.dropped || 0}</strong></span>
          </>
        ) : (
          <span style={{ color: 'var(--text-muted)' }}>Hover any time bucket to inspect exact worker concurrency, completions, failures, and drops.</span>
        )}
      </div>

      <svg
        viewBox={`0 0 ${W} 248`}
        className="overseer-graph-svg"
        role="img"
        aria-label={`Worker count and outcomes timeline over ${timeline.window}`}
      >
        {/* Top band gridlines */}
        {[0, 0.5, 1].map(frac => {
          const val = Math.round(topScaleMax * frac);
          const y = yTop(val);
          return (
            <g key={frac}>
              <line x1={padL} x2={W - padR} y1={y} y2={y} stroke="var(--border-color)" strokeWidth="1" strokeDasharray={frac === 0 ? undefined : '2 3'} />
              <text x={padL - 6} y={y + 4} textAnchor="end" className="overseer-graph-axis-label">{val}</text>
            </g>
          );
        })}

        {/* MaxPending reference line */}
        {maxPending > 0 && maxPending <= topScaleMax && (
          <g>
            <line x1={padL} x2={W - padR} y1={yTop(maxPending)} y2={yTop(maxPending)} stroke="#d97706" strokeWidth="1.2" strokeDasharray="5 4" />
            <text x={W - padR - 4} y={yTop(maxPending) - 4} textAnchor="end" fill="#d97706" fontSize="10" fontWeight="600">
              MaxPending {maxPending}
            </text>
          </g>
        )}

        {/* Active workers area & line */}
        <path d={activeArea} fill="#0969da" fillOpacity="0.16" />
        <path d={activeLine} fill="none" stroke="#0969da" strokeWidth="2.2" strokeLinejoin="round" />

        {/* Queued depth line */}
        {hasQueued && (
          <path d={queuedLine} fill="none" stroke="#d97706" strokeWidth="1.8" strokeDasharray="4 3" strokeLinejoin="round" />
        )}

        {/* Bottom band baseline */}
        <line x1={padL} x2={W - padR} y1={botY1} y2={botY1} stroke="var(--border-color)" strokeWidth="1" />
        <text x={padL - 6} y={botY0 + 8} textAnchor="end" className="overseer-graph-axis-label">{maxBarTotal}</text>
        <text x={padL - 6} y={botY1 + 3} textAnchor="end" className="overseer-graph-axis-label">0</text>

        {/* Stacked outcome bars */}
        {points.map((p, i) => {
          const cx = xCenter(i);
          const segs = [
            { val: p.completed || 0, color: '#2da44e' },
            { val: p.failed || 0, color: '#d73a49' },
            { val: p.engineUnavailable || 0, color: '#e36209' },
            { val: p.dropped || 0, color: '#8b949e' },
          ];
          let yCur = botY1;
          return (
            <g key={p.t || i}>
              {segs.map((s, si) => {
                if (s.val <= 0) return null;
                const h = Math.max(2, (s.val / maxBarTotal) * botH);
                yCur -= h;
                return (
                  <rect
                    key={si}
                    x={cx - barW / 2}
                    y={yCur}
                    width={barW}
                    height={h}
                    rx={1.5}
                    fill={s.color}
                    fillOpacity={hoverIdx === null || hoverIdx === i ? 0.9 : 0.45}
                  />
                );
              })}

              {/* X-axis tick label */}
              {i % labelStride === 0 && (
                <text x={cx} y={240} textAnchor="middle" className="overseer-graph-axis-label">
                  {formatBucketLabel(p.t, timeline.window)}
                </text>
              )}

              {/* Hover crosshair & hit target */}
              {hoverIdx === i && (
                <>
                  <line x1={cx} x2={cx} y1={topY0} y2={botY1} stroke="var(--text-muted)" strokeWidth="1" strokeDasharray="3 3" />
                  <circle cx={cx} cy={yTop(p.active || 0)} r={4} fill="#0969da" stroke="var(--bg-card)" strokeWidth="1.5" />
                </>
              )}
              <rect
                x={padL + i * stepX}
                y={topY0}
                width={stepX}
                height={botY1 - topY0}
                fill="transparent"
                onMouseEnter={() => setHoverIdx(i)}
                onMouseLeave={() => setHoverIdx(null)}
              />
            </g>
          );
        })}
      </svg>
    </div>
  );
}

const OverseerGraph = ({ overseer }) => {
  const [data, setData] = useState(null);
  const [error, setError] = useState('');
  const [groupBy, setGroupBy] = useState('recipe'); // 'recipe' | 'bot' | 'engine'
  const [windowKey, setWindowKey] = useState('24h'); // '6h' | '24h' | '7d'
  const [includePaused, setIncludePaused] = useState(false);
  const [selection, setSelection] = useState(null); // { id, label, itemIds }
  const [inspectorTab, setInspectorTab] = useState('blocked'); // 'blocked' | 'active' | 'queued' | 'all'
  const [search, setSearch] = useState('');
  const [session, setSession] = useState(null);
  const [cardSandbox, setCardSandbox] = useState(null);
  const [retryModal, setRetryModal] = useState(null); // { sandbox, reason }
  const [retryBusy, setRetryBusy] = useState(false);

  const apiBase = `/api/overseers/${encodeURIComponent(overseer)}`;

  const load = useCallback(() => {
    if (!overseer) return;
    fetch(`${apiBase}/workers-graph?window=${encodeURIComponent(windowKey)}`)
      .then(res => (res.ok ? res.json() : res.text().then(t => Promise.reject(new Error(t || `HTTP ${res.status}`)))))
      .then(payload => {
        setData(payload);
        setError('');
      })
      .catch(err => setError(`${err.message || err}`));
  }, [apiBase, overseer, windowKey]);

  useEffect(() => {
    setSelection(null);
    load();
    let timer = null;
    const start = () => {
      if (!timer) timer = setInterval(load, POLL_MS);
    };
    const stop = () => {
      if (timer) {
        clearInterval(timer);
        timer = null;
      }
    };
    const onVisibility = () => {
      if (document.hidden) stop();
      else {
        load();
        start();
      }
    };
    if (!document.hidden) start();
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      stop();
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [load]);

  // Clear selection when grouping axis changes so stale node IDs do not linger.
  const handleGroupByChange = (next) => {
    setGroupBy(next);
    setSelection(null);
  };

  const handleToggleSelection = (next) => {
    if (!next) {
      setSelection(null);
      return;
    }
    setSelection(prev => (prev && prev.id === next.id ? null : next));
  };

  const flowModel = useMemo(
    () => buildFlowModel(data, { groupBy, includePaused }),
    [data, groupBy, includePaused]
  );

  const selectionIds = useMemo(
    () => (selection && selection.itemIds ? new Set(selection.itemIds) : null),
    [selection]
  );

  const filteredWorkers = useMemo(
    () => filterWorkers(data && data.workers, { selectionIds, tab: inspectorTab, search }),
    [data, selectionIds, inspectorTab, search]
  );

  const confirmRetry = () => {
    if (!retryModal || retryBusy) return;
    setRetryBusy(true);
    fetch(`${apiBase}/sandbox-card/${encodeURIComponent(retryModal.sandbox)}/lifecycle`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action: 'retry' }),
    })
      .then(res => (res.ok ? load() : res.text().then(t => Promise.reject(new Error(t || `HTTP ${res.status}`)))))
      .then(() => setRetryModal(null))
      .catch(err => setError(`Clear & retry failed: ${err.message || err}`))
      .finally(() => setRetryBusy(false));
  };

  const cap = (data && data.capacity) || {};
  const maxPending = cap.maxPending || 0;
  const activeTotal = (cap.activeWorkers || 0) + (cap.startingWorkers || 0);
  const utilPct = maxPending > 0 ? Math.min(100, Math.round((activeTotal / maxPending) * 100)) : 0;
  const utilColor = utilPct >= 100 ? '#d73a49' : utilPct >= 80 ? '#d97706' : '#0969da';

  const geminiKeys = data && data.resources && data.resources.geminiKeys;
  const githubLimits = (data && data.resources && data.resources.githubLimits) || [];
  const lowestGH = githubLimits.length > 0 ? githubLimits[0] : null;
  const fleetBlocks = (data && data.fleetBlocks) || [];
  const topReasons = (data && data.topReasons) || [];
  const recentDrops = (data && data.recentDrops) || [];
  const counts = useMemo(() => {
    const list = (data && data.workers) || [];
    let blocked = 0;
    let active = 0;
    let queued = 0;
    list.forEach(w => {
      if (w.state === 'blocked') blocked++;
      if (w.state === 'active' || w.state === 'starting') active++;
      if (w.state === 'queued' || ['cooldown', 'sandbox_busy', 'capacity_full', 'engine_backoff', 'drain_upgrade'].includes(w.blockCategory)) queued++;
    });
    return { blocked, active, queued, all: list.length };
  }, [data]);

  return (
    <div className="overseer-graph-page">
      {/* Controls Bar */}
      <div className="overseer-graph-toolbar">
        <div className="overseer-graph-control-group">
          <span className="overseer-graph-label">Group workers by</span>
          <div className="overseer-graph-segmented" role="group" aria-label="Group workers by">
            {[
              ['recipe', 'Recipe'],
              ['bot', 'Bot / Role'],
              ['engine', 'Engine'],
            ].map(([k, label]) => (
              <button
                key={k}
                type="button"
                className={`btn btn-sm ${groupBy === k ? 'btn-primary' : 'btn-secondary'}`}
                onClick={() => handleGroupByChange(k)}
              >
                {label}
              </button>
            ))}
          </div>
          <label className="overseer-graph-checkbox">
            <input
              type="checkbox"
              checked={includePaused}
              onChange={e => { setIncludePaused(e.target.checked); setSelection(null); }}
            />
            Show idle / paused ({cap.idleItems || 0})
          </label>
        </div>

        <div className="overseer-graph-control-group">
          <span className="overseer-graph-label">History</span>
          <div className="overseer-graph-segmented" role="group" aria-label="Timeline window">
            {['6h', '24h', '7d'].map(w => (
              <button
                key={w}
                type="button"
                className={`btn btn-sm ${windowKey === w ? 'btn-primary' : 'btn-secondary'}`}
                onClick={() => setWindowKey(w)}
              >
                {w}
              </button>
            ))}
          </div>
          <button type="button" className="btn btn-sm btn-secondary" onClick={load} title="Refresh now">
            ↻ Refresh
          </button>
        </div>
      </div>

      {error && (
        <div className="overseer-graph-banner overseer-graph-banner-critical" role="alert">
          <strong>Failed to load workers graph:</strong> {error}
        </div>
      )}

      {data && data.warnings && data.warnings.length > 0 && (
        <div className="overseer-graph-banner overseer-graph-banner-info">
          {data.warnings.join(' ')}
        </div>
      )}

      {/* Fleet-Wide Blocker Alert Strip */}
      {fleetBlocks.length > 0 && (
        <div className="overseer-graph-fleet-blocks" data-testid="fleet-blocks">
          {fleetBlocks.map(fb => (
            <div key={fb.id} className={`overseer-graph-banner overseer-graph-banner-${fb.severity}`}>
              <div style={{ fontWeight: 700 }}>
                {fb.severity === 'critical' ? '🛑 ' : fb.severity === 'warning' ? '⚠️ ' : 'ℹ️ '}
                {fb.title}
                {fb.affectedCount > 0 && (
                  <span className="overseer-graph-pill">{fb.affectedCount} queued affected</span>
                )}
              </div>
              <div style={{ fontSize: '0.84rem', marginTop: '2px', opacity: 0.92 }}>
                {fb.detail}
                {fb.until && ` (until ${formatUntil(fb.until)})`}
              </div>
            </div>
          ))}
        </div>
      )}

      {/* KPI Capacity Ribbon */}
      <div className="overseer-graph-kpi-grid">
        <div className="overseer-graph-kpi-card">
          <div className="overseer-graph-kpi-title">Active Workers</div>
          <div className="overseer-graph-kpi-value" style={{ color: utilColor }}>
            {cap.activeWorkers || 0}
            {maxPending > 0 && <span className="overseer-graph-kpi-sub"> / {maxPending}</span>}
          </div>
          {maxPending > 0 ? (
            <div className="overseer-graph-meter" title={`${utilPct}% of MaxPending (${maxPending})`}>
              <div className="overseer-graph-meter-fill" style={{ width: `${utilPct}%`, backgroundColor: utilColor }} />
            </div>
          ) : (
            <div className="overseer-graph-kpi-meta">MaxPending cap not reported</div>
          )}
        </div>

        <div className="overseer-graph-kpi-card">
          <div className="overseer-graph-kpi-title">Starting / Scheduling</div>
          <div className="overseer-graph-kpi-value" style={{ color: (cap.unschedulablePods || 0) > 0 ? '#d73a49' : '#0969da' }}>
            {(cap.startingWorkers || 0) + (cap.unschedulablePods || 0)}
          </div>
          <div className="overseer-graph-kpi-meta">
            {(cap.unschedulablePods || 0) > 0
              ? `${cap.unschedulablePods} unschedulable · ${cap.startingWorkers || 0} starting`
              : `${cap.startingWorkers || 0} pods starting`}
          </div>
        </div>

        <div className="overseer-graph-kpi-card">
          <div className="overseer-graph-kpi-title">Queued Pending</div>
          <div className="overseer-graph-kpi-value">{cap.queuedTasks || 0}</div>
          <div className="overseer-graph-kpi-meta">
            {(cap.criticalQueued || 0) > 0
              ? <span style={{ color: '#d73a49', fontWeight: 600 }}>{cap.criticalQueued} critical priority</span>
              : `${cap.pausedSandboxes || 0} paused sandboxes`}
          </div>
        </div>

        <div className="overseer-graph-kpi-card">
          <div className="overseer-graph-kpi-title">Blocked / Attention</div>
          <div className="overseer-graph-kpi-value" style={{ color: (cap.blockedItems || 0) > 0 ? '#d73a49' : '#2da44e' }}>
            {cap.blockedItems || 0}
          </div>
          <div className="overseer-graph-kpi-meta">
            Infra {cap.infraBlocked || 0} · Work {cap.workBlocked || 0} · Fleet {cap.fleetBlocked || 0}
          </div>
        </div>

        <div className="overseer-graph-kpi-card">
          <div className="overseer-graph-kpi-title">API Headroom</div>
          <div className="overseer-graph-kpi-value" style={{ fontSize: '1.15rem', marginTop: '4px' }}>
            {geminiKeys ? `Keys ${geminiKeys.active}/${geminiKeys.total}` : 'Keys —'}
          </div>
          <div className="overseer-graph-kpi-meta">
            {lowestGH
              ? `GH (${lowestGH.token}): ${lowestGH.remaining.toLocaleString()}/${lowestGH.limit.toLocaleString()}`
              : 'GitHub quota not reported'}
          </div>
        </div>
      </div>

      {/* Main Panel A: Live Workers & Blockers Flow Graph */}
      <div className="overseer-graph-card">
        <div className="overseer-graph-card-header">
          <div>
            <h3 style={{ margin: 0 }}>Live Worker Allocation &amp; Blocker Flow</h3>
            <div className="overseer-graph-subtitle">
              Hover any node or ribbon to trace paths; click to filter the drill-down inspector below.
            </div>
          </div>
          {selection && (
            <button
              type="button"
              className="btn btn-sm btn-secondary"
              onClick={() => setSelection(null)}
              data-testid="clear-graph-selection"
            >
              Filter: {selection.label} ({selection.itemIds.length}) ✕
            </button>
          )}
        </div>
        {!data && !error ? (
          <div className="overseer-graph-empty">Loading worker topology for {overseer}…</div>
        ) : (
          <WorkerFlowGraph
            model={flowModel}
            groupBy={groupBy}
            selection={selection}
            onSelect={handleToggleSelection}
          />
        )}
      </div>

      {/* Main Panel B: Workers & Outcomes Over Time */}
      <div className="overseer-graph-card">
        <div className="overseer-graph-card-header">
          <div>
            <h3 style={{ margin: 0 }}>Workers &amp; Outcomes Over Time ({windowKey})</h3>
            <div className="overseer-graph-subtitle">
              {data && data.timeline && data.timeline.source === 'sessions-fallback'
                ? 'Synthesized from recorded sandbox sessions (upgrade overseer watch daemon for full journal timeline).'
                : 'Peak concurrent workers, completions, failures, engine 429/503 capacity errors, and drops from the watch journal.'}
            </div>
          </div>
        </div>
        {data && <WorkerTimelineChart timeline={data.timeline} />}
      </div>

      {/* Panel C: Top Blocker Root Causes + Resource & Rule Gates */}
      <div className="overseer-graph-split">
        <div className="overseer-graph-card">
          <div className="overseer-graph-card-header">
            <h3 style={{ margin: 0 }}>Where &amp; Why Blocked (Root Causes)</h3>
          </div>
          {topReasons.length === 0 ? (
            <div className="overseer-graph-empty" style={{ padding: '18px' }}>
              No blocked workers or queued tasks right now.
            </div>
          ) : (
            <div className="overseer-graph-reason-list">
              {topReasons.map((r, idx) => {
                const maxC = topReasons[0].count || 1;
                const pct = Math.max(6, Math.round((r.count / maxC) * 100));
                const badge = LAYER_BADGE[r.layer];
                const barColor = SEVERITY_COLOR[r.severity] || '#d97706';
                const selId = `reason:${idx}`;
                const isSel = selection && selection.id === selId;
                return (
                  <button
                    key={`${r.category}-${r.reason}`}
                    type="button"
                    className={`overseer-graph-reason-row ${isSel ? 'selected' : ''}`}
                    onClick={() => handleToggleSelection({ id: selId, label: r.reason, itemIds: r.itemIds })}
                  >
                    <div className="overseer-graph-reason-top">
                      <span className="overseer-graph-reason-text">
                        {badge && (
                          <span className="overseer-graph-layer-tag" style={{ color: badge.color, backgroundColor: badge.bg }}>
                            {badge.text}
                          </span>
                        )}
                        {r.reason}
                      </span>
                      <strong style={{ color: barColor }}>{r.count}</strong>
                    </div>
                    <div className="overseer-graph-meter" style={{ height: '6px' }}>
                      <div className="overseer-graph-meter-fill" style={{ width: `${pct}%`, backgroundColor: barColor }} />
                    </div>
                  </button>
                );
              })}
            </div>
          )}

          {recentDrops.length > 0 && (
            <div style={{ marginTop: '14px', borderTop: '1px solid var(--border-color)', paddingTop: '10px' }}>
              <div style={{ fontSize: '0.8rem', fontWeight: 700, color: 'var(--text-secondary)', marginBottom: '6px' }}>
                Recent Dispatcher Drops ({recentDrops.length})
              </div>
              <ul className="overseer-graph-drop-list">
                {recentDrops.slice(0, 5).map((d, i) => (
                  <li key={`${d.fileName}-${d.at}-${i}`}>
                    <strong>#{d.number || d.fileName}</strong> ({d.recipe || d.type}): {d.reason}
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>

        <div className="overseer-graph-card">
          <div className="overseer-graph-card-header">
            <h3 style={{ margin: 0 }}>API Headroom &amp; Watch Rule Gates</h3>
          </div>

          {geminiKeys && (
            <div style={{ marginBottom: '14px' }}>
              <div className="overseer-graph-gate-header">
                <span>Gemini API Keys</span>
                <span>{geminiKeys.active} active · {geminiKeys.quotaExceeded} quota · {geminiKeys.suspended} suspended</span>
              </div>
              <div className="overseer-graph-stacked-bar">
                {geminiKeys.total > 0 && (
                  <>
                    <div style={{ width: `${(geminiKeys.active / geminiKeys.total) * 100}%`, backgroundColor: '#2da44e' }} title={`Active: ${geminiKeys.active}`} />
                    <div style={{ width: `${(geminiKeys.quotaExceeded / geminiKeys.total) * 100}%`, backgroundColor: '#d97706' }} title={`Quota exceeded: ${geminiKeys.quotaExceeded}`} />
                    <div style={{ width: `${(geminiKeys.suspended / geminiKeys.total) * 100}%`, backgroundColor: '#d73a49' }} title={`Suspended: ${geminiKeys.suspended}`} />
                  </>
                )}
              </div>
            </div>
          )}

          {githubLimits.length > 0 && (
            <div style={{ marginBottom: '14px' }}>
              <div className="overseer-graph-gate-header">
                <span>GitHub Rate Limits</span>
                <span>Remaining / Limit</span>
              </div>
              <div style={{ display: 'flex', flexDirection: 'column', gap: '8px' }}>
                {githubLimits.slice(0, 6).map(rl => {
                  const pct = rl.limit > 0 ? Math.round((rl.remaining / rl.limit) * 100) : 100;
                  const c = pct <= 10 ? '#d73a49' : pct <= 25 ? '#d97706' : '#2da44e';
                  return (
                    <div key={`${rl.token}-${rl.resource}`}>
                      <div className="overseer-graph-gate-sub">
                        <span><code>{rl.token}</code> · {rl.resource}{rl.errors403 > 0 ? ` (${rl.errors403}×403)` : ''}</span>
                        <span>{rl.remaining.toLocaleString()} / {rl.limit.toLocaleString()}{rl.reset ? ` · resets ${formatUntil(rl.reset)}` : ''}</span>
                      </div>
                      <div className="overseer-graph-meter" style={{ height: '6px' }}>
                        <div className="overseer-graph-meter-fill" style={{ width: `${pct}%`, backgroundColor: c }} />
                      </div>
                    </div>
                  );
                })}
              </div>
            </div>
          )}

          {data && data.rules && (
            <div style={{ borderTop: '1px solid var(--border-color)', paddingTop: '10px' }}>
              <div className="overseer-graph-gate-header">
                <span>Watch Rule Gates</span>
                <span>{data.rules.gated || 0} held by gates</span>
              </div>
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: '6px', marginTop: '6px' }}>
                {Object.entries(data.rules.byRule || {}).map(([rule, t]) => (
                  <Chip
                    key={rule}
                    text={`${rule}: ${t.run || 0} run${t.giveUp ? ` · ${t.giveUp} give-up` : ''}${t.dropped ? ` · ${t.dropped} drop` : ''}`}
                    color={t.giveUp || t.dropped ? RUN_STYLE.pending.color : RUN_STYLE.queued.color}
                    bg={t.giveUp || t.dropped ? RUN_STYLE.pending.bg : RUN_STYLE.queued.bg}
                    title={t.lastDrop ? `Last drop: ${t.lastDrop}` : rule}
                  />
                ))}
              </div>
            </div>
          )}
        </div>
      </div>

      {/* Drill-Down Inspector */}
      <div className="overseer-graph-card">
        <div className="overseer-graph-inspector-header">
          <div style={{ display: 'flex', gap: '6px', alignItems: 'center', flexWrap: 'wrap' }}>
            <h3 style={{ margin: '0 8px 0 0' }}>Worker Inspector</h3>
            {selection ? (
              <span className="overseer-graph-filter-pill">
                Graph filter: <strong>{selection.label}</strong>
                <button type="button" onClick={() => setSelection(null)} aria-label="Clear graph filter">✕</button>
              </span>
            ) : (
              [
                ['blocked', `Blocked (${counts.blocked})`],
                ['active', `Active (${counts.active})`],
                ['queued', `Queued (${counts.queued})`],
                ['all', `All (${counts.all})`],
              ].map(([k, label]) => (
                <button
                  key={k}
                  type="button"
                  className={`btn btn-sm ${inspectorTab === k ? 'btn-primary' : 'btn-secondary'}`}
                  onClick={() => setInspectorTab(k)}
                >
                  {label}
                </button>
              ))
            )}
          </div>
          <input
            type="search"
            placeholder="Filter by #, title, bot, sandbox, blocker…"
            aria-label="Filter inspected workers"
            value={search}
            onChange={e => setSearch(e.target.value)}
            style={{ minWidth: '240px', padding: '5px 9px' }}
          />
        </div>

        <div className="table-responsive">
          <table className="work-table" style={{ width: '100%' }}>
            <thead>
              <tr style={{ textAlign: 'left', borderBottom: '2px solid var(--border-color)', fontSize: 'small', color: 'var(--text-secondary)' }}>
                <th style={{ padding: '6px 8px', width: '1%' }}>#</th>
                <th style={{ padding: '6px 8px' }}>Work Item</th>
                <th style={{ padding: '6px 8px' }}>Worker / Recipe</th>
                <th style={{ padding: '6px 8px' }}>Bot / Engine</th>
                <th style={{ padding: '6px 8px' }}>Status &amp; Blocker Detail</th>
                <th style={{ padding: '6px 8px', textAlign: 'right' }}>Actions</th>
              </tr>
            </thead>
            <tbody>
              {filteredWorkers.length === 0 ? (
                <tr>
                  <td colSpan="6" style={{ padding: '20px 8px', color: 'var(--text-secondary)', textAlign: 'center' }}>
                    No workers match the current selection.
                  </td>
                </tr>
              ) : (
                filteredWorkers.map(w => {
                  const href = safeHref(w.htmlUrl);
                  const prHref = safeHref(w.prUrl);
                  const om = OUTCOME_META[outcomeKeyForWorker(w)] || OUTCOME_META.run_failed;
                  const layerBadge = w.blockLayer && LAYER_BADGE[w.blockLayer];
                  const chipStyle = w.state === 'active' || w.state === 'starting'
                    ? RUN_STYLE.running
                    : w.state === 'blocked'
                      ? RUN_STYLE.failed
                      : w.state === 'queued'
                        ? RUN_STYLE.queued
                        : RUN_STYLE.done;

                  return (
                    <tr key={w.id} data-testid={`inspector-row-${w.id}`}>
                      <td className="work-num" style={{ padding: '7px 8px', whiteSpace: 'nowrap' }}>
                        {w.kind === 'agent' || w.kind === 'chore' ? '⚙' : `${w.kind === 'issue' ? '◉' : '⇄'} #${w.number}`}
                        {w.updatedAt && (
                          <div style={{ fontSize: '0.72rem', color: 'var(--text-muted)' }}>{ageOf(w.updatedAt)}</div>
                        )}
                      </td>
                      <td style={{ padding: '7px 8px', maxWidth: '320px' }}>
                        <div style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                          {href ? (
                            <a href={href} target="_blank" rel="noopener noreferrer" title={w.title}>{w.title}</a>
                          ) : (
                            <span title={w.title}>{w.title}</span>
                          )}
                        </div>
                        {w.pr > 0 && (
                          <div style={{ fontSize: '0.78rem', color: 'var(--text-secondary)' }}>
                            {prHref ? (
                              <a href={prHref} target="_blank" rel="noopener noreferrer">↳ PR #{w.pr}</a>
                            ) : (
                              <span>↳ PR #{w.pr}</span>
                            )}
                          </div>
                        )}
                      </td>
                      <td style={{ padding: '7px 8px', whiteSpace: 'nowrap' }}>
                        {w.sandbox && (
                          <button
                            type="button"
                            onClick={() => setCardSandbox(w.sandbox)}
                            title={`${w.sandbox} (${w.podState || 'unknown'}) — open sandbox card`}
                            style={{ border: 'none', background: 'none', padding: 0, cursor: 'pointer', marginRight: '6px', verticalAlign: 'middle' }}
                          >
                            <img src={agentSandboxIcon} alt="sandbox" style={{ height: '18px', verticalAlign: 'middle', opacity: w.podState === 'paused' ? 0.55 : 1 }} />
                          </button>
                        )}
                        {w.sandbox && w.task ? (
                          <button
                            type="button"
                            onClick={() => setSession({ sandbox: w.sandbox, task: w.task })}
                            title={`Open session ${w.task} in ${w.sandbox}`}
                            style={{ border: 'none', background: 'none', padding: 0, cursor: 'pointer' }}
                          >
                            <Chip text={humanizeRecipe(w.recipe)} color={chipStyle.color} bg={chipStyle.bg}>
                              <SessionMark engine={w.engine} />
                            </Chip>
                          </button>
                        ) : (
                          <Chip text={w.rank ? `${humanizeRecipe(w.recipe)} #${w.rank}` : humanizeRecipe(w.recipe)} color={chipStyle.color} bg={chipStyle.bg} />
                        )}
                      </td>
                      <td style={{ padding: '7px 8px', whiteSpace: 'nowrap', fontSize: '0.84rem' }}>
                        {w.bot ? (
                          <span>
                            <strong>{w.bot}</strong>
                            {w.role && <span style={{ color: 'var(--text-muted)', marginLeft: '4px' }}>({w.role})</span>}
                          </span>
                        ) : (
                          <span style={{ color: 'var(--text-muted)' }}>—</span>
                        )}
                        {w.engine && (
                          <span style={{ marginLeft: '6px' }}>
                            <EngineIcon engine={w.engine} size={15} />
                          </span>
                        )}
                      </td>
                      <td style={{ padding: '7px 8px' }}>
                        <div style={{ display: 'flex', alignItems: 'center', gap: '6px', flexWrap: 'wrap' }}>
                          {layerBadge && (
                            <span className="overseer-graph-layer-tag" style={{ color: layerBadge.color, backgroundColor: layerBadge.bg }}>
                              {layerBadge.text}
                            </span>
                          )}
                          <strong style={{ color: om.color, fontSize: '0.84rem' }}>{om.label}</strong>
                          {w.podReason && w.podReason !== 'Running' && (
                            <code style={{ fontSize: '0.76rem' }}>{w.podReason}</code>
                          )}
                        </div>
                        {w.blockDetail && (
                          <div className="overseer-graph-detail" title={w.blockDetail}>
                            {w.blockDetail}
                          </div>
                        )}
                      </td>
                      <td style={{ padding: '7px 8px', textAlign: 'right', whiteSpace: 'nowrap' }}>
                        {w.requiresHuman && w.sandbox && (
                          <button
                            type="button"
                            className="btn btn-sm btn-secondary"
                            onClick={() => setRetryModal({ sandbox: w.sandbox, reason: w.blockDetail })}
                          >
                            Clear &amp; retry
                          </button>
                        )}
                      </td>
                    </tr>
                  );
                })
              )}
            </tbody>
          </table>
        </div>
      </div>

      {/* Inline React confirmation modal (no native window.confirm/alert) */}
      {retryModal && (
        <div className="modal-overlay" role="dialog" aria-modal="true" aria-labelledby="retry-modal-title" onClick={() => !retryBusy && setRetryModal(null)}>
          <div className="modal-content" style={{ maxWidth: '480px', textAlign: 'left' }} onClick={e => e.stopPropagation()}>
            <h4 id="retry-modal-title" style={{ margin: 0 }}>Clear requires-human mark?</h4>
            <p style={{ margin: '6px 0', fontSize: '0.9rem', color: 'var(--text-secondary)' }}>
              Sandbox <code>{retryModal.sandbox}</code> is currently held back:
            </p>
            <div className="overseer-graph-modal-reason">{retryModal.reason || 'Requires human review'}</div>
            <p style={{ margin: '6px 0 12px', fontSize: '0.85rem', color: 'var(--text-secondary)' }}>
              Clearing this mark allows the Overseer dispatcher to queue and retry tasks in this sandbox again.
            </p>
            <div style={{ display: 'flex', justifyContent: 'flex-end', gap: '8px' }}>
              <button type="button" className="btn btn-sm btn-secondary" disabled={retryBusy} onClick={() => setRetryModal(null)}>
                Cancel
              </button>
              <button type="button" className="btn btn-sm btn-primary" disabled={retryBusy} onClick={confirmRetry}>
                {retryBusy ? 'Clearing…' : 'Confirm Clear & Retry'}
              </button>
            </div>
          </div>
        </div>
      )}

      {session && <SessionSlideOver session={session} onClose={() => setSession(null)} apiBase={apiBase} />}
      {cardSandbox && (
        <SandboxCard name={cardSandbox} namespace={`overseer-${overseer}`} onClose={() => setCardSandbox(null)} apiBase={apiBase} />
      )}
    </div>
  );
};

export default OverseerGraph;

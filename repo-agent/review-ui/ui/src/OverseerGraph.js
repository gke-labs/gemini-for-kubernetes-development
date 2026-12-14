import React, { useState, useEffect, useCallback, useMemo, useRef } from 'react';
import Chip from './Chip';
import SessionSlideOver from './SessionSlideOver';
import SandboxCard from './SandboxCard';
import { RUN_STYLE } from './WorkBits';
import WorkerFlowGraph from './WorkerFlowGraph';
import WorkerTimelineChart from './WorkerTimelineChart';
import WorkerInspector from './WorkerInspector';
import {
  LAYER_BADGE,
  OUTCOME_META,
  SEVERITY_COLOR,
  buildFlowModel,
  countInspectorTabs,
  filterWorkers,
  formatUntil,
  groupKeyForWorker,
  outcomeKeyForWorker,
  resolveSelection,
  safeHref,
} from './overseerGraphModel';

// Re-export pure model helpers for existing consumers/tests.
export {
  OUTCOME_META,
  buildFlowModel,
  filterWorkers,
  groupKeyForWorker,
  outcomeKeyForWorker,
  safeHref,
};

const POLL_MS = 10000;

// OverseerGraph: visual control center for an Overseer's worker fleet,
// what each worker is running, and where / why workers or tasks are blocked
// (GET /api/overseers/<name>/workers-graph).
const OverseerGraph = ({ overseer }) => {
  const [data, setData] = useState(null);
  const [error, setError] = useState('');
  const [groupBy, setGroupBy] = useState('recipe'); // 'recipe' | 'bot' | 'engine'
  const [windowKey, setWindowKey] = useState('24h'); // '6h' | '24h' | '7d'
  const [includePaused, setIncludePaused] = useState(false);
  const [selection, setSelection] = useState(null); // { kind, id, label, category?, reason? }
  const [inspectorTab, setInspectorTab] = useState('blocked'); // 'blocked' | 'active' | 'queued' | 'all'
  const [search, setSearch] = useState('');
  const [session, setSession] = useState(null);
  const [cardSandbox, setCardSandbox] = useState(null);
  const [retryModal, setRetryModal] = useState(null); // { sandbox, reason }
  const [retryBusy, setRetryBusy] = useState(false);
  const [retryError, setRetryError] = useState('');

  const requestSeqRef = useRef(0);
  const abortRef = useRef(null);
  const mountedRef = useRef(true);
  const apiBase = `/api/overseers/${encodeURIComponent(overseer)}`;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (abortRef.current) abortRef.current.abort();
    };
  }, []);

  // Reset overseer-scoped UI state immediately when switching overseers so
  // open modals/drawers or stale rows can never target the wrong overseer.
  useEffect(() => {
    setData(null);
    setError('');
    setSelection(null);
    setSearch('');
    setSession(null);
    setCardSandbox(null);
    setRetryModal(null);
    setRetryError('');
    setRetryBusy(false);
  }, [overseer]);

  const load = useCallback(() => {
    if (!overseer) return Promise.resolve();
    if (abortRef.current) abortRef.current.abort();
    const controller = typeof AbortController !== 'undefined' ? new AbortController() : null;
    abortRef.current = controller;
    const seq = ++requestSeqRef.current;

    const opts = controller ? { signal: controller.signal } : undefined;
    return fetch(`${apiBase}/workers-graph?window=${encodeURIComponent(windowKey)}`, opts)
      .then(res => (res.ok ? res.json() : res.text().then(t => Promise.reject(new Error(t || `HTTP ${res.status}`)))))
      .then(payload => {
        if (!mountedRef.current || seq !== requestSeqRef.current) return;
        setData(payload);
        setError('');
      })
      .catch(err => {
        if (!mountedRef.current || seq !== requestSeqRef.current) return;
        if (err && err.name === 'AbortError') return;
        setError(`${err.message || err}`);
      });
  }, [apiBase, overseer, windowKey]);

  useEffect(() => {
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
      if (abortRef.current) abortRef.current.abort();
    };
  }, [load]);

  const handleGroupByChange = (next) => {
    setGroupBy(next);
    setSelection(null);
  };

  const handleToggleSelection = (next) => {
    if (!next) {
      setSelection(null);
      return;
    }
    setSelection(prev => (prev && prev.kind === next.kind && prev.id === next.id ? null : next));
  };

  const flowModel = useMemo(
    () => buildFlowModel(data, { groupBy, includePaused }),
    [data, groupBy, includePaused]
  );

  const resolvedSelection = useMemo(
    () => resolveSelection(selection, flowModel, data),
    [selection, flowModel, data]
  );
  const selectionIds = resolvedSelection.ids;
  const activeSelection = useMemo(
    () => (selection ? { ...selection, label: resolvedSelection.label || selection.label } : null),
    [selection, resolvedSelection.label]
  );

  const filteredWorkers = useMemo(
    () => filterWorkers(data && data.workers, { selectionIds, tab: inspectorTab, search }),
    [data, selectionIds, inspectorTab, search]
  );

  const counts = useMemo(() => countInspectorTabs(data && data.workers), [data]);

  const confirmRetry = () => {
    if (!retryModal || retryBusy) return;
    setRetryBusy(true);
    setRetryError('');
    fetch(`${apiBase}/sandbox-card/${encodeURIComponent(retryModal.sandbox)}/lifecycle`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action: 'retry' }),
    })
      .then(res => (res.ok ? load() : res.text().then(t => Promise.reject(new Error(t || `HTTP ${res.status}`)))))
      .then(() => {
        if (!mountedRef.current) return;
        setRetryModal(null);
        setRetryError('');
      })
      .catch(err => {
        if (!mountedRef.current) return;
        setRetryError(`Clear & retry failed: ${err.message || err}`);
      })
      .finally(() => {
        if (mountedRef.current) setRetryBusy(false);
      });
  };

  const cap = (data && data.capacity) || {};
  const fleetBlocks = (data && data.fleetBlocks) || [];
  const topReasons = (data && data.topReasons) || [];
  const recentDrops = (data && data.recentDrops) || [];
  const geminiKeys = data && data.resources && data.resources.geminiKeys;
  const githubLimits = (data && data.resources && data.resources.githubLimits) || [];

  return (
    <div className="overseer-graph-page">
      <GraphToolbar
        groupBy={groupBy}
        includePaused={includePaused}
        idleItems={cap.idleItems || 0}
        windowKey={windowKey}
        onGroupByChange={handleGroupByChange}
        onIncludePausedChange={checked => { setIncludePaused(checked); setSelection(null); }}
        onWindowChange={setWindowKey}
        onRefresh={load}
      />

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

      {fleetBlocks.length > 0 && <FleetBlockerStrip blocks={fleetBlocks} />}

      <KpiCapacityRibbon cap={cap} geminiKeys={geminiKeys} githubLimits={githubLimits} />

      <div className="overseer-graph-card">
        <div className="overseer-graph-card-header">
          <div>
            <h3 style={{ margin: 0 }}>Live Worker Allocation &amp; Blocker Flow</h3>
            <div className="overseer-graph-subtitle">
              Hover any node or ribbon to trace paths; click to filter the drill-down inspector below.
            </div>
          </div>
          {activeSelection && (
            <button
              type="button"
              className="btn btn-sm btn-secondary"
              onClick={() => setSelection(null)}
              data-testid="clear-graph-selection"
            >
              Filter: {activeSelection.label} ({selectionIds ? selectionIds.size : 0}) ✕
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
            selectionIds={selectionIds}
            onSelect={handleToggleSelection}
          />
        )}
      </div>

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

      <div className="overseer-graph-split">
        <RootCausesCard
          topReasons={topReasons}
          recentDrops={recentDrops}
          selection={selection}
          onSelectReason={handleToggleSelection}
        />
        <HeadroomAndGatesCard
          geminiKeys={geminiKeys}
          githubLimits={githubLimits}
          rules={data && data.rules}
        />
      </div>

      <WorkerInspector
        workers={filteredWorkers}
        counts={counts}
        selection={activeSelection}
        inspectorTab={inspectorTab}
        search={search}
        retryModal={retryModal}
        retryBusy={retryBusy}
        retryError={retryError}
        onClearSelection={() => setSelection(null)}
        onTabChange={setInspectorTab}
        onSearchChange={setSearch}
        onOpenSandbox={setCardSandbox}
        onOpenSession={setSession}
        onRequestRetry={modal => { setRetryError(''); setRetryModal(modal); }}
        onCancelRetry={() => { setRetryModal(null); setRetryError(''); }}
        onConfirmRetry={confirmRetry}
      />

      {session && <SessionSlideOver session={session} onClose={() => setSession(null)} apiBase={apiBase} />}
      {cardSandbox && (
        <SandboxCard name={cardSandbox} namespace={`overseer-${overseer}`} onClose={() => setCardSandbox(null)} apiBase={apiBase} />
      )}
    </div>
  );
};

function GraphToolbar({ groupBy, includePaused, idleItems, windowKey, onGroupByChange, onIncludePausedChange, onWindowChange, onRefresh }) {
  return (
    <div className="overseer-graph-toolbar">
      <div className="overseer-graph-control-group">
        <span className="overseer-graph-label">Group workers by</span>
        <div className="overseer-graph-segmented" role="group" aria-label="Group workers by">
          {[['recipe', 'Recipe'], ['bot', 'Bot / Role'], ['engine', 'Engine']].map(([k, label]) => (
            <button
              key={k}
              type="button"
              className={`btn btn-sm ${groupBy === k ? 'btn-primary' : 'btn-secondary'}`}
              onClick={() => onGroupByChange(k)}
            >
              {label}
            </button>
          ))}
        </div>
        <label className="overseer-graph-checkbox">
          <input
            type="checkbox"
            checked={includePaused}
            onChange={e => onIncludePausedChange(e.target.checked)}
          />
          Show idle / paused ({idleItems})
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
              onClick={() => onWindowChange(w)}
            >
              {w}
            </button>
          ))}
        </div>
        <button type="button" className="btn btn-sm btn-secondary" onClick={onRefresh} title="Refresh now">
          ↻ Refresh
        </button>
      </div>
    </div>
  );
}

function FleetBlockerStrip({ blocks }) {
  return (
    <div className="overseer-graph-fleet-blocks" data-testid="fleet-blocks">
      {blocks.map(fb => (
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
  );
}

function KpiCapacityRibbon({ cap, geminiKeys, githubLimits }) {
  const maxPending = cap.maxPending || 0;
  const activeTotal = (cap.activeWorkers || 0) + (cap.startingWorkers || 0);
  const utilPct = maxPending > 0 ? Math.min(100, Math.round((activeTotal / maxPending) * 100)) : 0;
  const utilColor = utilPct >= 100 ? '#d73a49' : utilPct >= 80 ? '#d97706' : '#0969da';
  const lowestGH = githubLimits.length > 0 ? githubLimits[0] : null;

  return (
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
            ? `GH (${lowestGH.token}): ${(lowestGH.remaining ?? 0).toLocaleString()}/${(lowestGH.limit ?? 0).toLocaleString()}`
            : 'GitHub quota not reported'}
        </div>
      </div>
    </div>
  );
}

function RootCausesCard({ topReasons, recentDrops, selection, onSelectReason }) {
  return (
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
          {topReasons.map(r => {
            const maxC = topReasons[0].count || 1;
            const pct = Math.max(6, Math.round((r.count / maxC) * 100));
            const badge = LAYER_BADGE[r.layer];
            const barColor = SEVERITY_COLOR[r.severity] || '#d97706';
            const selId = `reason:${r.category}\0${r.reason}`;
            const isSel = Boolean(selection && selection.kind === 'reason' && selection.id === selId);
            return (
              <button
                key={`${r.category}-${r.reason}`}
                type="button"
                className={`overseer-graph-reason-row ${isSel ? 'selected' : ''}`}
                onClick={() => onSelectReason({ kind: 'reason', id: selId, category: r.category, reason: r.reason, label: r.reason })}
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
  );
}

function HeadroomAndGatesCard({ geminiKeys, githubLimits, rules }) {
  return (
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
              const limit = rl.limit ?? 0;
              const remaining = rl.remaining ?? 0;
              const pct = limit > 0 ? Math.round((remaining / limit) * 100) : 100;
              const c = pct <= 10 ? '#d73a49' : pct <= 25 ? '#d97706' : '#2da44e';
              return (
                <div key={`${rl.token}-${rl.resource}`}>
                  <div className="overseer-graph-gate-sub">
                    <span><code>{rl.token}</code> · {rl.resource}{rl.errors403 > 0 ? ` (${rl.errors403}×403)` : ''}</span>
                    <span>{remaining.toLocaleString()} / {limit.toLocaleString()}{rl.reset ? ` · resets ${formatUntil(rl.reset)}` : ''}</span>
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

      {rules && (
        <div style={{ borderTop: '1px solid var(--border-color)', paddingTop: '10px' }}>
          <div className="overseer-graph-gate-header">
            <span>Watch Rule Gates</span>
            <span>{rules.gated || 0} held by gates</span>
          </div>
          <div style={{ display: 'flex', flexWrap: 'wrap', gap: '6px', marginTop: '6px' }}>
            {Object.entries(rules.byRule || {}).map(([rule, t]) => (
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
  );
}

export default OverseerGraph;

import React, { useEffect } from 'react';
import agentSandboxIcon from './agent-sandbox-icon.svg';
import Chip from './Chip';
import { EngineIcon, SessionMark, RUN_STYLE, ageOf } from './WorkBits';
import {
  LAYER_BADGE,
  OUTCOME_META,
  humanizeRecipe,
  outcomeKeyForWorker,
  safeHref,
} from './overseerGraphModel';

// WorkerInspector renders the filterable drill-down table of workers/tasks and
// the inline React confirmation modal for Clear & retry.
export default function WorkerInspector({
  workers,
  counts,
  selection,
  inspectorTab,
  search,
  retryModal,
  retryBusy,
  retryError,
  onClearSelection,
  onTabChange,
  onSearchChange,
  onOpenSandbox,
  onOpenSession,
  onRequestRetry,
  onCancelRetry,
  onConfirmRetry,
}) {
  return (
    <>
      <div className="overseer-graph-card">
        <div className="overseer-graph-inspector-header">
          <div style={{ display: 'flex', gap: '6px', alignItems: 'center', flexWrap: 'wrap' }}>
            <h3 style={{ margin: '0 8px 0 0' }}>Worker Inspector</h3>
            {selection ? (
              <span className="overseer-graph-filter-pill">
                Graph filter: <strong>{selection.label}</strong>
                <button type="button" onClick={onClearSelection} aria-label="Clear graph filter">✕</button>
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
                  onClick={() => onTabChange(k)}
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
            onChange={e => onSearchChange(e.target.value)}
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
              {workers.length === 0 ? (
                <tr>
                  <td colSpan="6" style={{ padding: '20px 8px', color: 'var(--text-secondary)', textAlign: 'center' }}>
                    No workers match the current selection.
                  </td>
                </tr>
              ) : (
                workers.map(w => (
                  <WorkerInspectorRow
                    key={w.id}
                    worker={w}
                    onOpenSandbox={onOpenSandbox}
                    onOpenSession={onOpenSession}
                    onRequestRetry={onRequestRetry}
                  />
                ))
              )}
            </tbody>
          </table>
        </div>
      </div>

      {retryModal && (
        <RetryConfirmModal
          retryModal={retryModal}
          retryBusy={retryBusy}
          retryError={retryError}
          onCancel={onCancelRetry}
          onConfirm={onConfirmRetry}
        />
      )}
    </>
  );
}

function WorkerInspectorRow({ worker: w, onOpenSandbox, onOpenSession, onRequestRetry }) {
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
    <tr data-testid={`inspector-row-${w.id}`}>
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
            onClick={() => onOpenSandbox(w.sandbox)}
            title={`${w.sandbox} (${w.podState || 'unknown'}) — open sandbox card`}
            style={{ border: 'none', background: 'none', padding: 0, cursor: 'pointer', marginRight: '6px', verticalAlign: 'middle' }}
          >
            <img src={agentSandboxIcon} alt="sandbox" style={{ height: '18px', verticalAlign: 'middle', opacity: w.podState === 'paused' ? 0.55 : 1 }} />
          </button>
        )}
        {w.sandbox && w.task ? (
          <button
            type="button"
            onClick={() => onOpenSession({ sandbox: w.sandbox, task: w.task })}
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
            onClick={() => onRequestRetry({ sandbox: w.sandbox, reason: w.blockDetail })}
          >
            Clear &amp; retry
          </button>
        )}
      </td>
    </tr>
  );
}

function RetryConfirmModal({ retryModal, retryBusy, retryError, onCancel, onConfirm }) {
  useEffect(() => {
    const onKeyDown = (e) => {
      if (e.key === 'Escape' && !retryBusy) {
        onCancel();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [retryBusy, onCancel]);

  return (
    <div className="modal-overlay" role="dialog" aria-modal="true" aria-labelledby="retry-modal-title" onClick={() => !retryBusy && onCancel()}>
      <div className="modal-content" style={{ maxWidth: '480px', textAlign: 'left' }} onClick={e => e.stopPropagation()}>
        <h4 id="retry-modal-title" style={{ margin: 0 }}>Clear requires-human mark?</h4>
        <p style={{ margin: '6px 0', fontSize: '0.9rem', color: 'var(--text-secondary)' }}>
          Sandbox <code>{retryModal.sandbox}</code> is currently held back:
        </p>
        <div className="overseer-graph-modal-reason">{retryModal.reason || 'Requires human review'}</div>
        {retryError && (
          <div className="overseer-graph-banner overseer-graph-banner-critical" role="alert" style={{ margin: '8px 0' }}>
            {retryError}
          </div>
        )}
        <p style={{ margin: '6px 0 12px', fontSize: '0.85rem', color: 'var(--text-secondary)' }}>
          Clearing this mark allows the Overseer dispatcher to queue and retry tasks in this sandbox again.
        </p>
        <div style={{ display: 'flex', justifyContent: 'flex-end', gap: '8px' }}>
          <button type="button" className="btn btn-sm btn-secondary" disabled={retryBusy} onClick={onCancel}>
            Cancel
          </button>
          <button type="button" className="btn btn-sm btn-primary" disabled={retryBusy} onClick={onConfirm}>
            {retryBusy ? 'Clearing…' : 'Confirm Clear & Retry'}
          </button>
        </div>
      </div>
    </div>
  );
}

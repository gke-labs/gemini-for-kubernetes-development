import React from 'react';
import { createRoot } from 'react-dom/client';
import { act as domAct } from 'react-dom/test-utils';

jest.mock('react-markdown', () => ({ children }) => children);
jest.mock('remark-gfm', () => 'gfm-plugin-stub');
jest.mock('xterm', () => ({ Terminal: class { open() {} write() {} dispose() {} onData() {} loadAddon() {} } }));
jest.mock('xterm-addon-fit', () => ({ FitAddon: class { fit() {} } }));

const OverseerGraph = require('./OverseerGraph').default;
const { buildFlowModel, filterWorkers, safeHref, groupKeyForWorker, outcomeKeyForWorker } = require('./OverseerGraph');

const act = React.act || domAct;
global.IS_REACT_ACT_ENVIRONMENT = true;
const flush = () => act(async () => { await Promise.resolve(); await Promise.resolve(); await Promise.resolve(); });

const KCC = 'https://github.com/GoogleCloudPlatform/k8s-config-connector';

const SAMPLE_GRAPH = {
  overseer: 'kcc',
  generatedAt: '2026-12-12T10:00:00Z',
  daemonSyncing: false,
  capacity: {
    activeWorkers: 1,
    startingWorkers: 0,
    unschedulablePods: 1,
    maxPending: 40,
    maxActions: 40,
    queuedTasks: 1,
    criticalQueued: 1,
    blockedItems: 2,
    infraBlocked: 1,
    workBlocked: 1,
    fleetBlocked: 0,
    pausedSandboxes: 1,
    idleItems: 1,
  },
  fleetBlocks: [
    {
      id: 'engine-backoff',
      category: 'engine_backoff',
      severity: 'critical',
      title: 'Engine Capacity Backoff Active',
      detail: 'Model returned 429/503 capacity error',
      until: '2026-12-12T10:15:00Z',
      affectedCount: 1,
    },
  ],
  resources: {
    geminiKeys: { total: 4, active: 3, quotaExceeded: 1, suspended: 0 },
    githubLimits: [
      { token: 'watcher', resource: 'core', limit: 5000, remaining: 420, used: 4580, reset: '2026-12-12T10:30:00Z' },
    ],
    roles: {
      coder: ['hopper-coder-bot', 'ada-coder-bot', 'idle-coder-bot'],
      reviewer: ['reviewbot-robot'],
    },
    modes: { issue: 'enabled', pr: 'enabled', chores: 'enabled' },
  },
  workers: [
    {
      id: 'issue-101', kind: 'issue', number: 101, title: 'Implement AlloyDB backup',
      htmlUrl: `${KCC}/issues/101`, sandbox: 'fix-kcc-101', task: 'recipe-fix-1',
      recipe: 'fix', group: 'fix', bot: 'hopper-coder-bot', role: 'coder', engine: 'gemini',
      state: 'active', podState: 'running', updatedAt: '2026-12-12T09:50:00Z',
    },
    {
      id: 'issue-102', kind: 'issue', number: 102, title: 'Implement Spanner backup',
      htmlUrl: `${KCC}/issues/102`, sandbox: 'fix-kcc-102', task: 'recipe-fix-2',
      recipe: 'fix', group: 'fix', bot: 'ada-coder-bot', role: 'coder', engine: 'claude',
      state: 'blocked', podState: 'unschedulable', podReason: 'Unschedulable',
      blockCategory: 'pod_unschedulable', blockLayer: 'infra', blockDetail: '0/8 nodes available: 8 Insufficient cpu.',
      updatedAt: '2026-12-12T09:55:00Z',
    },
    {
      id: 'pr-201', kind: 'pr', number: 201, title: 'Unsafe URL test',
      htmlUrl: 'javascript:alert(1)', sandbox: 'fix-kcc-201', task: 'recipe-care-ci-1',
      recipe: 'care-ci', group: 'care', bot: 'hopper-coder-bot', role: 'coder', engine: 'gemini',
      state: 'blocked', podState: 'paused', requiresHuman: true,
      blockCategory: 'requires_human', blockLayer: 'work', blockDetail: 'push lease conflict',
      updatedAt: '2026-12-12T09:40:00Z',
    },
    {
      id: 'issue-105', kind: 'issue', number: 105, title: 'Paused issue',
      htmlUrl: `${KCC}/issues/105`, sandbox: 'fix-kcc-105',
      recipe: 'fix', group: 'fix', bot: 'hopper-coder-bot', role: 'coder', engine: 'gemini',
      state: 'paused', podState: 'paused',
    },
  ],
  blockers: [
    { category: 'pod_unschedulable', label: 'Pod Unschedulable', layer: 'infra', severity: 'critical', count: 1, itemIds: ['issue-102'] },
    { category: 'requires_human', label: 'Requires Human', layer: 'work', severity: 'critical', count: 1, itemIds: ['pr-201'] },
  ],
  topReasons: [
    { category: 'pod_unschedulable', layer: 'infra', severity: 'critical', reason: 'Pod Unschedulable: Insufficient CPU', count: 1, itemIds: ['issue-102'] },
    { category: 'requires_human', layer: 'work', severity: 'critical', reason: 'Requires human: push lease conflict', count: 1, itemIds: ['pr-201'] },
  ],
  recentDrops: [
    { fileName: 'task-pr-202-rule-ci.yaml', number: 202, type: 'pr-rule', recipe: 'care-ci', reason: 'head moved aaa→bbb', at: '2026-12-12T09:50:00Z' },
  ],
  timeline: {
    window: '24h',
    bucketSeconds: 3600,
    maxPending: 40,
    source: 'journal',
    points: [
      { t: '2026-12-12T08:00:00Z', active: 5, queued: 2, completed: 4, failed: 1, engineUnavailable: 0, dropped: 0 },
      { t: '2026-12-12T09:00:00Z', active: 8, queued: 6, completed: 3, failed: 0, engineUnavailable: 2, dropped: 1 },
    ],
  },
  rules: {
    since: '2026-12-12T00:00:00Z',
    records: 100,
    consistent: 100,
    gated: 2,
    byRule: { ci: { run: 10, giveUp: 1, dropped: 1, lastDrop: 'head moved aaa→bbb' } },
  },
};

describe('OverseerGraph pure helpers', () => {
  test('safeHref allows only http and https URLs', () => {
    expect(safeHref('https://github.com/org/repo/issues/1')).toBe('https://github.com/org/repo/issues/1');
    expect(safeHref('http://localhost:8080/test')).toBe('http://localhost:8080/test');
    expect(safeHref('javascript:alert(1)')).toBe('');
    expect(safeHref('data:text/html,<script>alert(1)</script>')).toBe('');
    expect(safeHref('')).toBe('');
  });

  test('buildFlowModel supports recipe, bot (with idle pool bots), and engine grouping', () => {
    const byRecipe = buildFlowModel(SAMPLE_GRAPH, { groupBy: 'recipe', includePaused: false });
    expect(byRecipe.visibleCount).toBe(3); // excludes paused issue-105
    expect(byRecipe.columns[1].map(n => n.rawKey)).toEqual(['fix', 'care-ci']);
    expect(byRecipe.columns[2].map(n => n.rawKey)).toEqual(['running', 'pod_unschedulable', 'requires_human']);
    expect(byRecipe.edges.length).toBeGreaterThan(0);

    const byBot = buildFlowModel(SAMPLE_GRAPH, { groupBy: 'bot', includePaused: false });
    // Idle configured bots appear with count 0.
    const idleBot = byBot.columns[1].find(n => n.rawKey === 'idle-coder-bot');
    expect(idleBot).toBeTruthy();
    expect(idleBot.count).toBe(0);
    expect(idleBot.sublabel).toBe('coder');

    const byEngine = buildFlowModel(SAMPLE_GRAPH, { groupBy: 'engine', includePaused: true });
    expect(byEngine.visibleCount).toBe(4);
    expect(byEngine.columns[1].map(n => n.rawKey).sort()).toEqual(['claude', 'gemini']);
  });

  test('groupKeyForWorker and outcomeKeyForWorker map states cleanly', () => {
    expect(groupKeyForWorker({ bot: '', role: '' }, 'bot').key).toBe('unassigned');
    expect(outcomeKeyForWorker({ state: 'active' })).toBe('running');
    expect(outcomeKeyForWorker({ state: 'queued' })).toBe('ready_queued');
    expect(outcomeKeyForWorker({ state: 'blocked', blockCategory: 'cooldown' })).toBe('cooldown');
  });

  test('filterWorkers filters by selectionIds, tab, and search', () => {
    expect(filterWorkers(SAMPLE_GRAPH.workers, { tab: 'blocked' }).map(w => w.id)).toEqual(['issue-102', 'pr-201']);
    expect(filterWorkers(SAMPLE_GRAPH.workers, { tab: 'active' }).map(w => w.id)).toEqual(['issue-101']);
    expect(filterWorkers(SAMPLE_GRAPH.workers, { selectionIds: new Set(['issue-102']) }).map(w => w.id)).toEqual(['issue-102']);
    expect(filterWorkers(SAMPLE_GRAPH.workers, { tab: 'all', search: 'insufficient cpu' }).map(w => w.id)).toEqual(['issue-102']);
  });
});

describe('OverseerGraph component', () => {
  let container;
  let root;

  beforeEach(() => {
    jest.useFakeTimers();
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
    global.fetch = jest.fn((url, opts) => {
      if (url.startsWith('/api/overseers/kcc/workers-graph')) {
        return Promise.resolve({ ok: true, json: () => Promise.resolve(SAMPLE_GRAPH) });
      }
      if (url === '/api/overseers/kcc/sandbox-card/fix-kcc-201/lifecycle' && opts && opts.method === 'POST') {
        return Promise.resolve({ ok: true, json: () => Promise.resolve({ ok: true }) });
      }
      return Promise.resolve({ ok: false, status: 404, text: () => Promise.resolve('not found') });
    });
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
    delete global.fetch;
    jest.useRealTimers();
  });

  const render = async () => {
    await act(async () => { root.render(<OverseerGraph overseer="kcc" />); });
    await flush();
  };

  test('renders KPIs, fleet blockers, flow graph, timeline, and sanitizes unsafe URLs', async () => {
    await render();
    expect(container.textContent).toContain('Engine Capacity Backoff Active');
    expect(container.textContent).toContain('Pod Unschedulable: Insufficient CPU');
    expect(container.textContent).toContain('Keys 3/4');
    expect(container.querySelector('[data-testid="node-outcome:pod_unschedulable"]')).not.toBeNull();
    // Unsafe javascript: URL on pr-201 must not be rendered as an anchor href.
    const unsafeRow = container.querySelector('[data-testid="inspector-row-pr-201"]');
    expect(unsafeRow).not.toBeNull();
    expect(unsafeRow.querySelector('a[href^="javascript:"]')).toBeNull();
    expect(unsafeRow.textContent).toContain('Unsafe URL test');
  });

  test('clicking a blocker node filters the inspector and clear resets it', async () => {
    await render();
    expect(container.querySelector('[data-testid="inspector-row-issue-102"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="inspector-row-pr-201"]')).not.toBeNull();

    const unschedNode = container.querySelector('[data-testid="node-outcome:pod_unschedulable"]');
    await act(async () => { unschedNode.dispatchEvent(new MouseEvent('click', { bubbles: true })); });

    expect(container.querySelector('[data-testid="inspector-row-issue-102"]')).not.toBeNull();
    expect(container.querySelector('[data-testid="inspector-row-pr-201"]')).toBeNull();

    const clearBtn = container.querySelector('[data-testid="clear-graph-selection"]');
    expect(clearBtn).not.toBeNull();
    await act(async () => { clearBtn.click(); });
    expect(container.querySelector('[data-testid="inspector-row-pr-201"]')).not.toBeNull();
  });

  test('switching timeline window re-fetches with the selected window parameter', async () => {
    await render();
    expect(global.fetch).toHaveBeenCalledWith('/api/overseers/kcc/workers-graph?window=24h');

    const btn6h = Array.from(container.querySelectorAll('button')).find(b => b.textContent.trim() === '6h');
    await act(async () => { btn6h.click(); });
    await flush();
    expect(global.fetch).toHaveBeenCalledWith('/api/overseers/kcc/workers-graph?window=6h');
  });

  test('Clear & retry uses an inline React modal instead of window.confirm and posts lifecycle retry', async () => {
    await render();
    const retryBtn = Array.from(container.querySelectorAll('button')).find(b => b.textContent.includes('Clear & retry'));
    expect(retryBtn).toBeTruthy();

    await act(async () => { retryBtn.click(); });
    expect(container.querySelector('[role="dialog"]')).not.toBeNull();
    expect(container.textContent).toContain('Clear requires-human mark?');

    const confirmBtn = Array.from(container.querySelectorAll('button')).find(b => b.textContent.includes('Confirm Clear & Retry'));
    await act(async () => { confirmBtn.click(); });
    await flush();

    expect(global.fetch).toHaveBeenCalledWith(
      '/api/overseers/kcc/sandbox-card/fix-kcc-201/lifecycle',
      expect.objectContaining({ method: 'POST', body: JSON.stringify({ action: 'retry' }) })
    );
  });
});

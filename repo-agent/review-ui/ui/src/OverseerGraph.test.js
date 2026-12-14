import React from 'react';
import { createRoot } from 'react-dom/client';
import { act as domAct } from 'react-dom/test-utils';

jest.mock('react-markdown', () => ({ children }) => children);
jest.mock('remark-gfm', () => 'gfm-plugin-stub');
jest.mock('xterm', () => ({ Terminal: class { open() {} write() {} dispose() {} onData() {} loadAddon() {} } }));
jest.mock('xterm-addon-fit', () => ({ FitAddon: class { fit() {} } }));

const OverseerGraph = require('./OverseerGraph').default;

const act = React.act || domAct;
global.IS_REACT_ACT_ENVIRONMENT = true;
const flush = () => act(async () => { await Promise.resolve(); await Promise.resolve(); await Promise.resolve(); });

const KCC = 'https://github.com/GoogleCloudPlatform/k8s-config-connector';

const SAMPLE_GRAPH = {
  overseer: 'kcc',
  generatedAt: '2026-12-12T10:00:00Z',
  daemonSyncing: false,
  capacity: {
    activeWorkers: 1, startingWorkers: 0, unschedulablePods: 1, maxPending: 40, maxActions: 40,
    queuedTasks: 1, criticalQueued: 1, blockedItems: 2, infraBlocked: 1, workBlocked: 1, fleetBlocked: 0,
    pausedSandboxes: 1, idleItems: 1,
  },
  fleetBlocks: [{
    id: 'engine-backoff', category: 'engine_backoff', severity: 'critical',
    title: 'Engine Capacity Backoff Active', detail: 'Model returned 429/503 capacity error',
    until: '2026-12-12T10:15:00Z', affectedCount: 1,
  }],
  resources: {
    geminiKeys: { total: 4, active: 3, quotaExceeded: 1, suspended: 0 },
    githubLimits: [{ token: 'watcher', resource: 'core', limit: 5000, remaining: 420, used: 4580, reset: '2026-12-12T10:30:00Z' }],
    roles: { coder: ['hopper-coder-bot', 'ada-coder-bot', 'idle-coder-bot'], reviewer: ['reviewbot-robot'] },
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
    window: '24h', bucketSeconds: 3600, maxPending: 40, source: 'journal',
    points: [
      { t: '2026-12-12T08:00:00Z', active: 5, queued: 2, completed: 4, failed: 1, engineUnavailable: 0, dropped: 0 },
      { t: '2026-12-12T09:00:00Z', active: 8, queued: 6, completed: 3, failed: 0, engineUnavailable: 2, dropped: 1 },
    ],
  },
  rules: {
    since: '2026-12-12T00:00:00Z', records: 100, consistent: 100, gated: 2,
    byRule: { ci: { run: 10, giveUp: 1, dropped: 1, lastDrop: 'head moved aaa→bbb' } },
  },
};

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
      if (url.startsWith('/api/overseers/other/workers-graph')) {
        return Promise.resolve({ ok: true, json: () => Promise.resolve({ ...SAMPLE_GRAPH, overseer: 'other', workers: [] }) });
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

  const renderGraph = async (overseer = 'kcc') => {
    await act(async () => { root.render(<OverseerGraph overseer={overseer} />); });
    await flush();
  };

  test('renders KPIs, fleet blockers, flow graph, timeline, and sanitizes unsafe URLs', async () => {
    await renderGraph();

    expect(container.textContent).toContain('Engine Capacity Backoff Active');
    expect(container.textContent).toContain('Pod Unschedulable: Insufficient CPU');
    expect(container.textContent).toContain('Keys 3/4');
    expect(container.querySelector('[data-testid="node-outcome:pod_unschedulable"]')).not.toBeNull();
    const unsafeRow = container.querySelector('[data-testid="inspector-row-pr-201"]');
    expect(unsafeRow.querySelector('a[href^="javascript:"]')).toBeNull();
  });

  test('clicking a blocker node filters the inspector and clear resets it', async () => {
    await renderGraph();

    const unschedNode = container.querySelector('[data-testid="node-outcome:pod_unschedulable"]');
    await act(async () => { unschedNode.dispatchEvent(new MouseEvent('click', { bubbles: true })); });
    const filteredOut = container.querySelector('[data-testid="inspector-row-pr-201"]');
    const clearBtn = container.querySelector('[data-testid="clear-graph-selection"]');
    await act(async () => { clearBtn.click(); });

    expect(filteredOut).toBeNull();
    expect(container.querySelector('[data-testid="inspector-row-pr-201"]')).not.toBeNull();
  });

  test('switching timeline window ignores stale earlier responses', async () => {
    let resolve6h;
    global.fetch = jest.fn(url => {
      if (url.includes('window=6h')) {
        return new Promise(res => { resolve6h = res; });
      }
      if (url.includes('window=7d')) {
        return Promise.resolve({ ok: true, json: () => Promise.resolve({ ...SAMPLE_GRAPH, capacity: { ...SAMPLE_GRAPH.capacity, activeWorkers: 77 } }) });
      }
      return Promise.resolve({ ok: true, json: () => Promise.resolve(SAMPLE_GRAPH) });
    });
    await renderGraph();

    const btn6h = Array.from(container.querySelectorAll('button')).find(b => b.textContent.trim() === '6h');
    const btn7d = Array.from(container.querySelectorAll('button')).find(b => b.textContent.trim() === '7d');
    await act(async () => { btn6h.click(); });
    await act(async () => { btn7d.click(); });
    await flush();
    // Stale 6h response resolves AFTER 7d already won.
    await act(async () => {
      resolve6h({ ok: true, json: () => Promise.resolve({ ...SAMPLE_GRAPH, capacity: { ...SAMPLE_GRAPH.capacity, activeWorkers: 1 } }) });
    });
    await flush();

    expect(container.textContent).toContain('77');
  });

  test('Clear & retry posts lifecycle retry and switching overseer closes any open retry modal', async () => {
    await renderGraph('kcc');
    const retryBtn = Array.from(container.querySelectorAll('button')).find(b => b.textContent.includes('Clear & retry'));
    await act(async () => { retryBtn.click(); });
    expect(container.querySelector('[role="dialog"]')).not.toBeNull();

    // Switching overseer must close the stale modal so it cannot target the wrong overseer.
    await renderGraph('other');
    expect(container.querySelector('[role="dialog"]')).toBeNull();

    // Switch back and confirm retry executes POST cleanly.
    await renderGraph('kcc');
    const retryBtn2 = Array.from(container.querySelectorAll('button')).find(b => b.textContent.includes('Clear & retry'));
    await act(async () => { retryBtn2.click(); });
    const confirmBtn = Array.from(container.querySelectorAll('button')).find(b => b.textContent.includes('Confirm Clear & Retry'));
    await act(async () => { confirmBtn.click(); });
    await flush();

    expect(global.fetch).toHaveBeenCalledWith(
      '/api/overseers/kcc/sandbox-card/fix-kcc-201/lifecycle',
      expect.objectContaining({ method: 'POST', body: JSON.stringify({ action: 'retry' }) })
    );
  });
});

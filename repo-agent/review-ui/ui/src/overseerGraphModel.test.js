import {
  buildFlowModel,
  countInspectorTabs,
  filterWorkers,
  groupKeyForWorker,
  outcomeKeyForWorker,
  resolveSelectionIds,
  safeHref,
} from './overseerGraphModel';

const SAMPLE_WORKERS = [
  { id: 'issue-101', number: 101, title: 'Active fix', recipe: 'fix', group: 'fix', bot: 'hopper', role: 'coder', engine: 'gemini', state: 'active' },
  { id: 'issue-102', number: 102, title: 'Unschedulable pod', recipe: 'fix', group: 'fix', bot: 'ada', role: 'coder', engine: 'claude', state: 'blocked', blockCategory: 'pod_unschedulable', blockLayer: 'infra', blockDetail: 'Insufficient CPU' },
  { id: 'pr-201', number: 201, title: 'Needs human', recipe: 'care-ci', group: 'care', bot: 'hopper', role: 'coder', engine: 'gemini', state: 'blocked', blockCategory: 'requires_human', blockLayer: 'work' },
  { id: 'issue-104', number: 104, title: 'Ready queued', recipe: 'review', group: 'review', bot: '', engine: 'gemini', state: 'queued' },
  { id: 'issue-105', number: 105, title: 'Paused issue', recipe: 'fix', group: 'fix', bot: 'hopper', role: 'coder', engine: 'gemini', state: 'paused' },
];

describe('overseerGraphModel', () => {
  test('safeHref allows only http and https URLs', () => {
    const inputs = [
      'https://github.com/org/repo/issues/1',
      'http://localhost:8080/test',
      'javascript:alert(1)',
      'data:text/html,<script>alert(1)</script>',
      '',
    ];

    const results = inputs.map(safeHref);

    expect(results).toEqual([
      'https://github.com/org/repo/issues/1',
      'http://localhost:8080/test',
      '',
      '',
      '',
    ]);
  });

  test('buildFlowModel groups by recipe and excludes paused workers by default', () => {
    const data = { workers: SAMPLE_WORKERS };

    const model = buildFlowModel(data, { groupBy: 'recipe', includePaused: false });

    expect(model.visibleCount).toBe(4);
    expect(model.columns[1].map(n => n.rawKey)).toEqual(['fix', 'care-ci', 'review']);
    expect(model.columns[2].map(n => n.rawKey)).toEqual(['running', 'ready_queued', 'pod_unschedulable', 'requires_human']);
  });

  test('buildFlowModel pre-seeds idle configured bots when grouping by bot', () => {
    const data = {
      workers: SAMPLE_WORKERS,
      resources: { roles: { coder: ['hopper', 'ada', 'idle-coder-bot'] } },
    };

    const model = buildFlowModel(data, { groupBy: 'bot', includePaused: false });

    const idleBot = model.columns[1].find(n => n.rawKey === 'idle-coder-bot');
    expect(idleBot).toBeTruthy();
    expect(idleBot.count).toBe(0);
    expect(idleBot.sublabel).toBe('coder');
  });

  test('buildFlowModel scales dense ribbons without inverting coordinates outside node bounds', () => {
    const denseWorkers = Array.from({ length: 12 }, (_, i) => ({
      id: `item-${i}`,
      recipe: `recipe-${i}`,
      state: 'queued',
    }));

    const model = buildFlowModel({ workers: denseWorkers }, { groupBy: 'recipe' });

    const intakeNode = model.columns[0][0];
    const outgoing = model.edges.filter(e => e.from === intakeNode.id);
    expect(outgoing).toHaveLength(12);
    outgoing.forEach(edge => {
      const m = edge.path.match(/M [\d.]+ ([\d.]+) C .* L [\d.]+ [\d.]+ C [\d.]+ [\d.]+, [\d.]+ ([\d.]+),/);
      expect(m).toBeTruthy();
      const y0t = Number(m[1]);
      const y0b = Number(m[2]);
      expect(y0t).toBeLessThanOrEqual(y0b);
      expect(y0b).toBeLessThanOrEqual(intakeNode.y + intakeNode.h);
    });
  });

  test('resolveSelectionIds tracks live updates across polls for nodes and root causes', () => {
    const dataV2 = {
      workers: [
        { id: 'issue-102', recipe: 'fix', state: 'blocked', blockCategory: 'pod_unschedulable' },
        { id: 'issue-999', recipe: 'fix', state: 'blocked', blockCategory: 'pod_unschedulable' },
      ],
      topReasons: [
        { category: 'pod_unschedulable', reason: 'Pod Unschedulable: Insufficient CPU', itemIds: ['issue-102', 'issue-999'] },
      ],
    };
    const modelV2 = buildFlowModel(dataV2, { groupBy: 'recipe' });

    const nodeIds = resolveSelectionIds({ kind: 'node', id: 'outcome:pod_unschedulable' }, modelV2, dataV2);
    const reasonIds = resolveSelectionIds({ kind: 'reason', category: 'pod_unschedulable', reason: 'Pod Unschedulable: Insufficient CPU' }, modelV2, dataV2);

    expect(Array.from(nodeIds).sort()).toEqual(['issue-102', 'issue-999']);
    expect(Array.from(reasonIds).sort()).toEqual(['issue-102', 'issue-999']);
  });

  test('countInspectorTabs and filterWorkers keep blocked, active, and queued mutually exclusive', () => {
    const counts = countInspectorTabs(SAMPLE_WORKERS);
    const blocked = filterWorkers(SAMPLE_WORKERS, { tab: 'blocked' });
    const active = filterWorkers(SAMPLE_WORKERS, { tab: 'active' });
    const queued = filterWorkers(SAMPLE_WORKERS, { tab: 'queued' });
    const searched = filterWorkers(SAMPLE_WORKERS, { tab: 'all', search: 'insufficient cpu' });

    expect(counts).toEqual({ blocked: 2, active: 1, queued: 1, all: 5 });
    expect(blocked.map(w => w.id)).toEqual(['issue-102', 'pr-201']);
    expect(active.map(w => w.id)).toEqual(['issue-101']);
    expect(queued.map(w => w.id)).toEqual(['issue-104']);
    expect(searched.map(w => w.id)).toEqual(['issue-102']);
  });

  test('groupKeyForWorker and outcomeKeyForWorker map fallback states cleanly', () => {
    const unassigned = groupKeyForWorker({ bot: '', role: '' }, 'bot');
    const outcomes = [
      outcomeKeyForWorker({ state: 'active' }),
      outcomeKeyForWorker({ state: 'queued' }),
      outcomeKeyForWorker({ state: 'blocked', blockCategory: 'cooldown' }),
    ];

    expect(unassigned.key).toBe('unassigned');
    expect(outcomes).toEqual(['running', 'ready_queued', 'cooldown']);
  });
});

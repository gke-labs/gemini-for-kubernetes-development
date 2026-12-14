import React from 'react';
import { createRoot } from 'react-dom/client';
import { act as domAct } from 'react-dom/test-utils';
import WorkerTimelineChart from './WorkerTimelineChart';

const act = React.act || domAct;
global.IS_REACT_ACT_ENVIRONMENT = true;

describe('WorkerTimelineChart', () => {
  let container;
  let root;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
  });

  afterEach(() => {
    act(() => root.unmount());
    container.remove();
  });

  test('deduplicates Y-axis ticks when max active is 1 and marks off-scale capacity cap in legend', () => {
    const timeline = {
      window: '24h',
      maxPending: 40,
      points: [
        { t: '2026-12-12T08:00:00Z', active: 1, completed: 1, failed: 0, engineUnavailable: 0, dropped: 0 },
        { t: '2026-12-12T09:00:00Z', active: 1, completed: 0, failed: 0, engineUnavailable: 0, dropped: 0 },
      ],
    };

    act(() => { root.render(<WorkerTimelineChart timeline={timeline} />); });

    const axisLabels = Array.from(container.querySelectorAll('.overseer-graph-axis-label')).map(el => el.textContent);
    const ones = axisLabels.filter(t => t === '1');
    // One "1" for top band axis and one "1" for bottom band maxBarTotal (no duplicate top-band "1").
    expect(ones).toHaveLength(2);
    expect(container.textContent).toContain('Capacity Cap: 40 (off-scale)');
  });

  test('clamps stacked bar segments within lower band height even with tiny segments at large scale', () => {
    const timeline = {
      window: '24h',
      maxPending: 10,
      points: [
        { t: '2026-12-12T08:00:00Z', active: 5, completed: 200, failed: 1, engineUnavailable: 1, dropped: 1 },
      ],
    };

    act(() => { root.render(<WorkerTimelineChart timeline={timeline} />); });

    const rects = Array.from(container.querySelectorAll('svg rect')).filter(r => r.getAttribute('fill') !== 'transparent');
    expect(rects).toHaveLength(4);
    rects.forEach(r => {
      expect(Number(r.getAttribute('y'))).toBeGreaterThanOrEqual(151.9);
    });
    // Single-point timeline renders a visible point circle.
    expect(container.querySelectorAll('svg circle').length).toBeGreaterThanOrEqual(1);
  });
});

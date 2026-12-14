import React from 'react';
import { createRoot } from 'react-dom/client';
import { act as domAct } from 'react-dom/test-utils';
import WorkerFlowGraph from './WorkerFlowGraph';
import { buildFlowModel } from './overseerGraphModel';

const act = React.act || domAct;
global.IS_REACT_ACT_ENVIRONMENT = true;

describe('WorkerFlowGraph', () => {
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

  test('renders nodes and emits stable node selection key on click', () => {
    const model = buildFlowModel({
      workers: [
        { id: 'issue-1', recipe: 'fix', state: 'active' },
        { id: 'issue-2', recipe: 'fix', state: 'blocked', blockCategory: 'pod_unschedulable', blockLayer: 'infra' },
      ],
    });
    const onSelect = jest.fn();

    act(() => {
      root.render(
        <WorkerFlowGraph model={model} groupBy="recipe" selection={null} selectionIds={null} onSelect={onSelect} />
      );
    });
    const node = container.querySelector('[data-testid="node-outcome:pod_unschedulable"]');
    act(() => {
      node.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    });

    expect(onSelect).toHaveBeenCalledWith({
      kind: 'node',
      id: 'outcome:pod_unschedulable',
      label: 'Pod Unschedulable',
    });
  });

  test('renders empty state prompt when no workers are visible', () => {
    const emptyModel = buildFlowModel({ workers: [] });

    act(() => {
      root.render(
        <WorkerFlowGraph model={emptyModel} groupBy="recipe" selection={null} selectionIds={null} onSelect={() => {}} />
      );
    });

    expect(container.textContent).toContain('Show idle / paused');
  });
});

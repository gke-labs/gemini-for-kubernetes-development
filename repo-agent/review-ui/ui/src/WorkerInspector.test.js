import React from 'react';
import { createRoot } from 'react-dom/client';
import { act as domAct } from 'react-dom/test-utils';
import WorkerInspector from './WorkerInspector';

const act = React.act || domAct;
global.IS_REACT_ACT_ENVIRONMENT = true;

describe('WorkerInspector', () => {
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

  test('sanitizes unsafe URLs and triggers Clear & retry request callback', () => {
    const workers = [{
      id: 'pr-201', kind: 'pr', number: 201, title: 'Unsafe URL test',
      htmlUrl: 'javascript:alert(1)', sandbox: 'fix-kcc-201',
      recipe: 'care-ci', bot: 'hopper', role: 'coder', engine: 'gemini',
      state: 'blocked', requiresHuman: true, blockCategory: 'requires_human', blockLayer: 'work', blockDetail: 'push lease conflict',
    }];
    const onRequestRetry = jest.fn();

    act(() => {
      root.render(
        <WorkerInspector
          workers={workers}
          counts={{ blocked: 1, active: 0, queued: 0, all: 1 }}
          selection={null}
          inspectorTab="blocked"
          search=""
          retryModal={null}
          retryBusy={false}
          retryError=""
          onClearSelection={() => {}}
          onTabChange={() => {}}
          onSearchChange={() => {}}
          onOpenSandbox={() => {}}
          onOpenSession={() => {}}
          onRequestRetry={onRequestRetry}
          onCancelRetry={() => {}}
          onConfirmRetry={() => {}}
        />
      );
    });
    const retryBtn = Array.from(container.querySelectorAll('button')).find(b => b.textContent.includes('Clear & retry'));
    act(() => { retryBtn.click(); });

    const row = container.querySelector('[data-testid="inspector-row-pr-201"]');
    expect(row.querySelector('a[href^="javascript:"]')).toBeNull();
    expect(onRequestRetry).toHaveBeenCalledWith({ sandbox: 'fix-kcc-201', reason: 'push lease conflict' });
  });

  test('displays retry errors inside the confirmation modal', () => {
    act(() => {
      root.render(
        <WorkerInspector
          workers={[]}
          counts={{ blocked: 0, active: 0, queued: 0, all: 0 }}
          selection={null}
          inspectorTab="blocked"
          search=""
          retryModal={{ sandbox: 'fix-kcc-201', reason: 'push lease conflict' }}
          retryBusy={false}
          retryError="Clear & retry failed: HTTP 500"
          onClearSelection={() => {}}
          onTabChange={() => {}}
          onSearchChange={() => {}}
          onOpenSandbox={() => {}}
          onOpenSession={() => {}}
          onRequestRetry={() => {}}
          onCancelRetry={() => {}}
          onConfirmRetry={() => {}}
        />
      );
    });

    const dialog = container.querySelector('[role="dialog"]');
    expect(dialog).not.toBeNull();
    expect(dialog.textContent).toContain('Clear & retry failed: HTTP 500');
  });

  test('closes retry modal on Escape when idle and ignores Escape while busy', () => {
    const onCancel = jest.fn();

    act(() => {
      root.render(
        <WorkerInspector
          workers={[]}
          counts={{ blocked: 0, active: 0, queued: 0, all: 0 }}
          selection={null}
          inspectorTab="blocked"
          search=""
          retryModal={{ sandbox: 'fix-kcc-201', reason: 'push lease conflict' }}
          retryBusy={true}
          retryError=""
          onClearSelection={() => {}}
          onTabChange={() => {}}
          onSearchChange={() => {}}
          onOpenSandbox={() => {}}
          onOpenSession={() => {}}
          onRequestRetry={() => {}}
          onCancelRetry={onCancel}
          onConfirmRetry={() => {}}
        />
      );
    });
    act(() => { window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' })); });
    expect(onCancel).not.toHaveBeenCalled();

    act(() => {
      root.render(
        <WorkerInspector
          workers={[]}
          counts={{ blocked: 0, active: 0, queued: 0, all: 0 }}
          selection={null}
          inspectorTab="blocked"
          search=""
          retryModal={{ sandbox: 'fix-kcc-201', reason: 'push lease conflict' }}
          retryBusy={false}
          retryError=""
          onClearSelection={() => {}}
          onTabChange={() => {}}
          onSearchChange={() => {}}
          onOpenSandbox={() => {}}
          onOpenSession={() => {}}
          onRequestRetry={() => {}}
          onCancelRetry={onCancel}
          onConfirmRetry={() => {}}
        />
      );
    });
    act(() => { window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' })); });
    expect(onCancel).toHaveBeenCalledTimes(1);
  });
});

import React from 'react';
import {
    formatQueueTimestamp,
    getTimestampDetails,
    overseerRoute,
} from './Overseer';

// The page pulls in the work view, which pulls in the board's session
// slide-over (Research: react-markdown, ESM) and sandbox card (xterm,
// which measures a canvas jsdom lacks).
jest.mock('react-markdown', () => ({ children }) => children);
jest.mock('remark-gfm', () => 'gfm-plugin-stub');
jest.mock('xterm', () => ({ Terminal: class { open() {} write() {} dispose() {} onData() {} loadAddon() {} } }));
jest.mock('xterm-addon-fit', () => ({ FitAddon: class { fit() {} } }));

describe('formatQueueTimestamp', () => {
    test('returns "-" for falsy/empty values', () => {
        expect(formatQueueTimestamp(null)).toBe('-');
        expect(formatQueueTimestamp(undefined)).toBe('-');
        expect(formatQueueTimestamp('')).toBe('-');
    });

    test('returns raw string for invalid dates', () => {
        expect(formatQueueTimestamp('not-a-valid-date')).toBe('not-a-valid-date');
    });

    test('formats valid timestamps with exact date and relative time', () => {
        const now = 1750000000000; // Fixed timestamp in ms
        const originalDateNow = Date.now;
        Date.now = jest.fn(() => now);

        const getText = (node) => {
            if (!node || !node.props) return '';
            const c = node.props.children;
            return Array.isArray(c) ? c.join('') : String(c || '');
        };

        try {
            // 1. Future / just now
            const futureDate = new Date(now + 5000).toISOString();
            const futureRes = formatQueueTimestamp(futureDate);
            expect(futureRes).toBeTruthy();
            expect(getText(futureRes.props.children[1])).toBe('(just now)');

            // 2. Seconds ago (< 60s)
            const secondsAgoDate = new Date(now - 25 * 1000).toISOString();
            const secondsRes = formatQueueTimestamp(secondsAgoDate);
            expect(getText(secondsRes.props.children[1])).toBe('(25s ago)');

            // 3. Minutes ago (< 60m)
            const minutesAgoDate = new Date(now - 12 * 60 * 1000).toISOString();
            const minutesRes = formatQueueTimestamp(minutesAgoDate);
            expect(getText(minutesRes.props.children[1])).toBe('(12m ago)');

            // 4. Hours ago (< 24h)
            const hoursAgoDate = new Date(now - (3 * 3600 * 1000 + 45 * 60 * 1000)).toISOString();
            const hoursRes = formatQueueTimestamp(hoursAgoDate);
            expect(getText(hoursRes.props.children[1])).toBe('(3h 45m ago)');

            // 5. Days ago (>= 24h)
            const daysAgoDate = new Date(now - (2 * 24 * 3600 * 1000 + 5 * 3600 * 1000)).toISOString();
            const daysRes = formatQueueTimestamp(daysAgoDate);
            expect(getText(daysRes.props.children[1])).toBe('(2d 5h ago)');

            // Check that exact localized date string is rendered as first child
            const exactExpected = new Date(daysAgoDate).toLocaleString();
            expect(getText(daysRes.props.children[0])).toBe(exactExpected);
        } finally {
            Date.now = originalDateNow;
        }
    });
});

describe('getTimestampDetails', () => {
    test('returns null for falsy/empty values', () => {
        expect(getTimestampDetails(null)).toBeNull();
        expect(getTimestampDetails(undefined)).toBeNull();
        expect(getTimestampDetails('')).toBeNull();
    });

    test('returns null for invalid dates', () => {
        expect(getTimestampDetails('not-a-valid-date')).toBeNull();
    });

    test('returns correct details for valid date', () => {
        const now = 1750000000000;
        const originalDateNow = Date.now;
        Date.now = jest.fn(() => now);

        try {
            const dateStr = new Date(now - 5000).toISOString();
            const details = getTimestampDetails(dateStr);
            expect(details).toEqual({
                exact: new Date(dateStr).toLocaleString(),
                rel: '5s ago'
            });
        } finally {
            Date.now = originalDateNow;
        }
    });
});

describe('overseerRoute', () => {
    test('parses overseer name and optional sub-tab', () => {
        expect(overseerRoute('#/overseers/kcc')).toEqual({ name: 'kcc', tab: 'work' });
        expect(overseerRoute('#/overseers/kcc/graph')).toEqual({ name: 'kcc', tab: 'graph' });
        expect(overseerRoute('#/overseers/kcc/queue')).toEqual({ name: 'kcc', tab: 'queue' });
        expect(overseerRoute('#/overseers/kcc/logs')).toEqual({ name: 'kcc', tab: 'logs' });
        expect(overseerRoute('#/overseers/kcc/keys')).toEqual({ name: 'kcc', tab: 'keys' });
    });

    test('rejects unknown tabs and popped-out task sessions', () => {
        expect(overseerRoute('#/overseers/kcc/unknown')).toBeNull();
        expect(overseerRoute('#/overseers/kcc/task-session/fix-kcc-1/recipe-fix-1')).toBeNull();
        expect(overseerRoute('#/sessions')).toBeNull();
    });
});


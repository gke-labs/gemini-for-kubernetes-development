import React, { useState } from 'react';
import { formatBucketLabel } from './overseerGraphModel';

const CHART_WIDTH = 980;
const PAD_L = 42;
const PAD_R = 18;
const PLOT_W = CHART_WIDTH - PAD_L - PAD_R;
const TOP_Y0 = 16;
const TOP_Y1 = 126;
const TOP_H = TOP_Y1 - TOP_Y0;
const BOT_Y0 = 152;
const BOT_Y1 = 222;
const BOT_H = BOT_Y1 - BOT_Y0;
const MIN_BAR_SEG_PX = 2;

// WorkerTimelineChart renders a synchronized dual-band SVG chart:
// upper band: active workers area + queued line + MaxPending cap;
// lower band: stacked completed / failed / 429-503 / dropped bars.
export default function WorkerTimelineChart({ timeline }) {
  const [hoverIdx, setHoverIdx] = useState(null);
  const points = (timeline && timeline.points) || [];

  if (!points.length) {
    return <div className="overseer-graph-empty">No timeline buckets recorded yet.</div>;
  }

  const n = points.length;
  const stepX = PLOT_W / Math.max(1, n);
  const xCenter = (i) => PAD_L + i * stepX + stepX / 2;

  const maxPending = timeline.maxPending || 0;
  const dataMaxActive = Math.max(1, ...points.map(p => Math.max(p.active || 0, p.queued || 0)));
  const showCapLine = maxPending > 0 && maxPending <= dataMaxActive * 3;
  const topScaleMax = showCapLine ? Math.max(dataMaxActive, maxPending) : dataMaxActive;
  const yTop = (v) => TOP_Y1 - (Math.min(v, topScaleMax) / Math.max(1, topScaleMax)) * TOP_H;

  const maxBarTotal = Math.max(1, ...points.map(p => (p.completed || 0) + (p.failed || 0) + (p.engineUnavailable || 0) + (p.dropped || 0)));
  const hasQueued = points.some(p => (p.queued || 0) > 0);
  const yTicks = computeTopAxisTicks(topScaleMax);

  const activeLine = points.map((p, i) => `${i === 0 ? 'M' : 'L'} ${xCenter(i)} ${yTop(p.active || 0)}`).join(' ');
  const activeArea = `${activeLine} L ${xCenter(n - 1)} ${TOP_Y1} L ${xCenter(0)} ${TOP_Y1} Z`;
  const queuedLine = hasQueued ? points.map((p, i) => `${i === 0 ? 'M' : 'L'} ${xCenter(i)} ${yTop(p.queued || 0)}`).join(' ') : '';

  const barW = Math.max(4, Math.min(26, stepX * 0.62));
  const labelStride = Math.max(1, Math.ceil(n / 7));
  const hovered = hoverIdx !== null && points[hoverIdx] ? points[hoverIdx] : null;

  return (
    <div>
      <div className="overseer-graph-timeline-legend">
        <span><span className="dot" style={{ backgroundColor: '#0969da' }} /> Active Workers (peak)</span>
        {hasQueued && <span><span className="dot" style={{ backgroundColor: '#d97706' }} /> Queued Depth</span>}
        {showCapLine && <span><span className="dash-sample" /> Capacity Cap ({maxPending})</span>}
        {maxPending > 0 && !showCapLine && (
          <span style={{ color: 'var(--text-muted)' }}>Capacity Cap: {maxPending} (off-scale)</span>
        )}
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
        viewBox={`0 0 ${CHART_WIDTH} 248`}
        className="overseer-graph-svg"
        role="img"
        aria-label={`Worker count and outcomes timeline over ${timeline.window}`}
      >
        {yTicks.map(val => {
          const y = yTop(val);
          return (
            <g key={val}>
              <line x1={PAD_L} x2={CHART_WIDTH - PAD_R} y1={y} y2={y} stroke="var(--border-color)" strokeWidth="1" strokeDasharray={val === 0 ? undefined : '2 3'} />
              <text x={PAD_L - 6} y={y + 4} textAnchor="end" className="overseer-graph-axis-label">{val}</text>
            </g>
          );
        })}

        {showCapLine && (
          <g>
            <line x1={PAD_L} x2={CHART_WIDTH - PAD_R} y1={yTop(maxPending)} y2={yTop(maxPending)} stroke="#d97706" strokeWidth="1.2" strokeDasharray="5 4" />
            <text x={CHART_WIDTH - PAD_R - 4} y={yTop(maxPending) - 4} textAnchor="end" fill="#d97706" fontSize="10" fontWeight="600">
              MaxPending {maxPending}
            </text>
          </g>
        )}

        {n > 1 ? (
          <>
            <path d={activeArea} fill="#0969da" fillOpacity="0.16" />
            <path d={activeLine} fill="none" stroke="#0969da" strokeWidth="2.2" strokeLinejoin="round" />
            {hasQueued && (
              <path d={queuedLine} fill="none" stroke="#d97706" strokeWidth="1.8" strokeDasharray="4 3" strokeLinejoin="round" />
            )}
          </>
        ) : (
          <>
            <circle cx={xCenter(0)} cy={yTop(points[0].active || 0)} r={4} fill="#0969da" />
            {hasQueued && <circle cx={xCenter(0)} cy={yTop(points[0].queued || 0)} r={3.5} fill="#d97706" />}
          </>
        )}

        <line x1={PAD_L} x2={CHART_WIDTH - PAD_R} y1={BOT_Y1} y2={BOT_Y1} stroke="var(--border-color)" strokeWidth="1" />
        <text x={PAD_L - 6} y={BOT_Y0 + 8} textAnchor="end" className="overseer-graph-axis-label">{maxBarTotal}</text>
        <text x={PAD_L - 6} y={BOT_Y1 + 3} textAnchor="end" className="overseer-graph-axis-label">0</text>

        {points.map((p, i) => {
          const cx = xCenter(i);
          const segs = computeStackedSegments(p, maxBarTotal);
          let yCur = BOT_Y1;
          return (
            <g key={p.t || i}>
              {segs.map((s, si) => {
                yCur -= s.height;
                return (
                  <rect
                    key={si}
                    x={cx - barW / 2}
                    y={yCur}
                    width={barW}
                    height={s.height}
                    rx={1.5}
                    fill={s.color}
                    fillOpacity={hoverIdx === null || hoverIdx === i ? 0.9 : 0.45}
                  />
                );
              })}

              {i % labelStride === 0 && (
                <text x={cx} y={240} textAnchor="middle" className="overseer-graph-axis-label">
                  {formatBucketLabel(p.t, timeline.window)}
                </text>
              )}

              {hoverIdx === i && (
                <>
                  <line x1={cx} x2={cx} y1={TOP_Y0} y2={BOT_Y1} stroke="var(--text-muted)" strokeWidth="1" strokeDasharray="3 3" />
                  <circle cx={cx} cy={yTop(p.active || 0)} r={4} fill="#0969da" stroke="var(--bg-card)" strokeWidth="1.5" />
                </>
              )}
              <rect
                x={PAD_L + i * stepX}
                y={TOP_Y0}
                width={stepX}
                height={BOT_Y1 - TOP_Y0}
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

function computeTopAxisTicks(topScaleMax) {
  const ticks = [0];
  const mid = Math.round(topScaleMax / 2);
  if (mid > 0 && mid < topScaleMax) ticks.push(mid);
  if (topScaleMax > 0) ticks.push(topScaleMax);
  return ticks;
}

// computeStackedSegments fits minimum-height bar segments inside BOT_H so
// stacked bars never overflow upward into the concurrency band.
function computeStackedSegments(point, maxBarTotal) {
  const active = [
    { val: point.completed || 0, color: '#2da44e' },
    { val: point.failed || 0, color: '#d73a49' },
    { val: point.engineUnavailable || 0, color: '#e36209' },
    { val: point.dropped || 0, color: '#8b949e' },
  ].filter(s => s.val > 0);

  if (active.length === 0) return [];
  const raw = active.map(s => Math.max(MIN_BAR_SEG_PX, (s.val / maxBarTotal) * BOT_H));
  const sum = raw.reduce((acc, h) => acc + h, 0);
  const scale = sum > BOT_H ? BOT_H / sum : 1;
  return active.map((s, idx) => ({ color: s.color, height: raw[idx] * scale }));
}

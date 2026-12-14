import React, { useState, useMemo } from 'react';
import { LAYER_BADGE } from './overseerGraphModel';

const COL_HEADER_X = [16, 372, 728];

// WorkerFlowGraph renders the interactive 3-column SVG Sankey topology
// (Fleet State & Intake -> Work Grouping -> Execution Outcome & Blockers).
export default function WorkerFlowGraph({ model, groupBy, selection, selectionIds, onSelect }) {
  const [hoveredId, setHoveredId] = useState(null);

  const activeHighlight = useMemo(() => {
    if (hoveredId) {
      const node = model.nodes.find(n => n.id === hoveredId);
      if (node) return new Set(node.itemIds);
      const edge = model.edges.find(e => e.id === hoveredId);
      if (edge) return new Set(edge.itemIds);
    }
    return selectionIds;
  }, [hoveredId, selectionIds, model]);

  const isHighlighted = (itemIds, id) => {
    if (!activeHighlight) return true;
    if (hoveredId === id || (selection && selection.id === id)) return true;
    return itemIds.some(i => activeHighlight.has(i));
  };

  if (model.visibleCount === 0 && model.nodes.length === 0) {
    return (
      <div className="overseer-graph-empty">
        No active, queued, or blocked workers right now. Toggle <strong>Show idle / paused</strong> to inspect resting sandboxes.
      </div>
    );
  }

  const colTitles = [
    '1. Fleet State & Intake',
    groupBy === 'bot' ? '2. Working By Bot & Role' : groupBy === 'engine' ? '2. Working By Engine' : '2. Working By Recipe / Task',
    '3. Execution Outcome & Blockers',
  ];

  const handleNodeKeyDown = (e, node) => {
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      onSelect({ kind: 'node', id: node.id, label: node.label });
    } else if (e.key === 'Escape') {
      onSelect(null);
    }
  };

  return (
    <div className="overseer-graph-svg-wrap">
      <svg
        viewBox={`0 0 ${model.width} ${model.height}`}
        className="overseer-graph-svg"
        role="img"
        aria-label="Overseer workers flow and blockers graph"
      >
        {colTitles.map((title, idx) => (
          <text key={title} x={COL_HEADER_X[idx]} y={20} className="overseer-graph-col-title">
            {title}
          </text>
        ))}

        <g>
          {model.edges.map(edge => {
            const lit = isHighlighted(edge.itemIds, edge.id);
            const selected = Boolean(selection && selection.kind === 'edge' && selection.id === edge.id);
            return (
              <path
                key={edge.id}
                d={edge.path}
                fill={edge.color}
                fillOpacity={selected ? 0.58 : lit ? 0.34 : 0.08}
                stroke={selected ? edge.color : 'none'}
                strokeWidth={selected ? 1.5 : 0}
                className="overseer-graph-ribbon"
                data-testid={`edge-${edge.id}`}
                onMouseEnter={() => setHoveredId(edge.id)}
                onMouseLeave={() => setHoveredId(null)}
                onClick={() => onSelect({ kind: 'edge', id: edge.id, label: `${edge.srcLabel} → ${edge.dstLabel}` })}
              >
                <title>{`${edge.srcLabel} → ${edge.dstLabel}: ${edge.count} item(s) — click to inspect`}</title>
              </path>
            );
          })}
        </g>

        <g>
          {model.nodes.map(node => {
            const lit = isHighlighted(node.itemIds, node.id);
            const selected = Boolean(selection && selection.kind === 'node' && selection.id === node.id);
            const isIdleSeed = node.count === 0;
            const layerBadge = node.layer && LAYER_BADGE[node.layer];
            const labelMaxChars = layerBadge ? 20 : 25;
            const displayLabel = node.label.length > labelMaxChars ? `${node.label.slice(0, labelMaxChars - 1)}…` : node.label;
            return (
              <g
                key={node.id}
                role="button"
                tabIndex={0}
                aria-pressed={selected}
                data-testid={`node-${node.id}`}
                className="overseer-graph-node"
                style={{ opacity: lit ? (isIdleSeed ? 0.65 : 1) : 0.25 }}
                onMouseEnter={() => setHoveredId(node.id)}
                onMouseLeave={() => setHoveredId(null)}
                onClick={() => onSelect({ kind: 'node', id: node.id, label: node.label })}
                onKeyDown={(e) => handleNodeKeyDown(e, node)}
              >
                <title>
                  {`${node.label}${node.sublabel ? ` (${node.sublabel})` : ''}: ${node.count} item(s)${layerBadge ? ` [${layerBadge.text}]` : ''} — click to filter`}
                </title>
                <rect
                  x={node.x}
                  y={node.y}
                  width={node.w}
                  height={node.h}
                  rx={6}
                  fill="var(--bg-card)"
                  stroke={selected ? node.color : 'var(--border-color)'}
                  strokeWidth={selected ? 2 : 1}
                  strokeDasharray={isIdleSeed ? '4 3' : undefined}
                />
                <rect x={node.x} y={node.y} width={5} height={node.h} rx={2} fill={node.color} />

                <text x={node.x + 14} y={node.y + (node.sublabel ? node.h / 2 - 2 : node.h / 2 + 4)} className="overseer-graph-node-label">
                  {displayLabel}
                </text>
                {node.sublabel && (
                  <text x={node.x + 14} y={node.y + node.h / 2 + 12} className="overseer-graph-node-sublabel">
                    {node.sublabel}
                  </text>
                )}

                {layerBadge && (
                  <g transform={`translate(${node.x + node.w - 86}, ${node.y + node.h / 2 - 9})`}>
                    <rect width={42} height={18} rx={9} fill={layerBadge.bg} />
                    <text x={21} y={12} textAnchor="middle" fill={layerBadge.color} fontSize="9.5" fontWeight="700">
                      {layerBadge.text}
                    </text>
                  </g>
                )}

                <g transform={`translate(${node.x + node.w - 38}, ${node.y + node.h / 2 - 10})`}>
                  <rect width={30} height={20} rx={10} fill={isIdleSeed ? 'var(--bg-secondary)' : node.color} fillOpacity={isIdleSeed ? 1 : 0.16} />
                  <text x={15} y={14} textAnchor="middle" fill={isIdleSeed ? 'var(--text-muted)' : node.color} fontSize="11.5" fontWeight="700">
                    {node.count}
                  </text>
                </g>
              </g>
            );
          })}
        </g>
      </svg>
    </div>
  );
}

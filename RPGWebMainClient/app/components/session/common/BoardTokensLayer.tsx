'use client';

import React, { useEffect, useMemo, useRef, useState } from 'react';
import type { Location } from '@/app/services/types2';

export interface BoardToken {
  id: string;
  name: string;
  color: string;
  /** Значок внутри круга: тот же, что у квадрата сущности. */
  icon?: React.ReactNode;
  /** Светлая заливка: подпись и значок тёмные. */
  dark?: boolean;
  col: number;
  row: number;
  span_w: number;
  span_h: number;
  x?: number | null;
  y?: number | null;
}

export type TokenMove = { col: number; row: number; x: number; y: number };
type Box = { x: number; y: number; w: number; h: number };
type Pt = { x: number; y: number };
type Trail = { key: number; id: string; from: Pt; to: Pt; r: number; color: string; start: number };

/** Сколько живёт след перемещения у тех, кто смотрит. */
export const TRAIL_MS = 5000;

function boxOf(
  token: BoardToken,
  pos: TokenMove,
  bgW: number,
  bgH: number,
  grid: Location['map_grid'] | null | undefined,
  snapped: boolean,
): Box {
  const spanW = Math.max(1, token.span_w || 1);
  const spanH = Math.max(1, token.span_h || 1);
  if (snapped && grid) {
    return {
      x: grid.origin_x + pos.col * grid.cell_w,
      y: grid.origin_y + pos.row * grid.cell_h,
      w: spanW * grid.cell_w,
      h: spanH * grid.cell_h,
    };
  }
  return {
    x: (pos.x ?? 0.05) * bgW,
    y: (pos.y ?? 0.05) * bgH,
    w: Math.max(28, (spanW / 12) * bgW),
    h: Math.max(28, (spanH / 12) * bgH),
  };
}

const center = (box: Box): Pt => ({ x: box.x + box.w / 2, y: box.y + box.h / 2 });
const posOf = (token: BoardToken): TokenMove => ({ col: token.col, row: token.row, x: token.x ?? 0.05, y: token.y ?? 0.05 });

function TokenShape({ token, box, opacity = 1 }: { token: BoardToken; box: Box; opacity?: number }) {
  const r = (Math.min(box.w, box.h) / 2) * 0.9;
  const c = center(box);
  const font = Math.max(9, Math.min(28, r * 0.5));
  const label = token.name.length > 14 ? `${token.name.slice(0, 13)}…` : token.name;
  const labelW = Math.max(r * 1.2, label.length * font * 0.58 + font);
  const ink = token.dark ? '#1f2937' : '#ffffff';
  return (
    <g opacity={opacity}>
      <circle cx={c.x} cy={c.y} r={r} fill={token.color} stroke="rgba(0,0,0,0.55)" strokeWidth={Math.max(1.5, r * 0.08)} />
      {token.icon ? (
        <foreignObject x={c.x - r * 0.62} y={c.y - r * 0.62} width={r * 1.24} height={r * 1.24} className="pointer-events-none">
          <div
            className="flex items-center justify-center w-full h-full overflow-hidden rounded-full [&_svg]:w-full [&_svg]:h-full [&_img]:w-full [&_img]:h-full [&_img]:object-cover"
            style={{ color: ink }}
          >
            {token.icon}
          </div>
        </foreignObject>
      ) : (
        <text x={c.x} y={c.y} textAnchor="middle" dominantBaseline="central" fontSize={r} fill={ink} fontWeight="bold">
          {token.name?.[0]?.toUpperCase() ?? '?'}
        </text>
      )}
      {label ? (
        <g className="pointer-events-none">
          <rect
            x={c.x - labelW / 2}
            y={c.y + r + font * 0.2}
            width={labelW}
            height={font * 1.4}
            rx={font * 0.4}
            fill="rgba(15,23,42,0.6)"
          />
          <text x={c.x} y={c.y + r + font * 0.9} textAnchor="middle" dominantBaseline="central" fontSize={font} fill="#ffffff">
            {label}
          </text>
        </g>
      ) : null}
    </g>
  );
}

/**
 * Токены на холсте. Мастер тянет токен только у себя: сервер узнаёт место один раз,
 * когда кнопку отпустили. У остальных новое место видно сразу, а от старого
 * к новому пять секунд гаснет след — каждый браузер рисует его сам.
 */
export function BoardTokensLayer({
  tokens,
  bgW,
  bgH,
  mapGrid,
  gridOn,
  editable,
  onTokenMove,
}: {
  tokens: BoardToken[];
  bgW: number;
  bgH: number;
  mapGrid?: Location['map_grid'] | null;
  gridOn: boolean;
  editable: boolean;
  onTokenMove?: (index: number, next: TokenMove) => void;
}) {
  const snapped = Boolean(gridOn && mapGrid && mapGrid.cell_w && mapGrid.cell_h);
  const [drag, setDrag] = useState<{ index: number; pos: TokenMove } | null>(null);
  const [trails, setTrails] = useState<Trail[]>([]);
  const [now, setNow] = useState(0);
  const previous = useRef<Map<string, { at: string; center: Pt }>>(new Map());
  const ownMoves = useRef<Map<string, Pt>>(new Map());
  const trailKey = useRef(0);

  const boxes = useMemo(
    () => tokens.map((token) => boxOf(token, posOf(token), bgW, bgH, mapGrid, snapped)),
    [tokens, bgW, bgH, mapGrid, snapped],
  );
  // След рисуем, только когда сдвинулся сам токен. Включили сетку или сменили её —
  // токен встаёт в клетку без следа.
  const placeOf = (token: BoardToken) => `${token.col}:${token.row}:${token.x ?? ''}:${token.y ?? ''}`;
  const signature = tokens.map((token) => `${token.id}=${placeOf(token)}`).join('|') + `#${snapped}:${bgW}:${bgH}`;

  useEffect(() => {
    const started = performance.now();
    const fresh: Trail[] = [];
    const seen = new Map<string, { at: string; center: Pt }>();
    tokens.forEach((token, index) => {
      const box = boxes[index];
      const to = center(box);
      const at = placeOf(token);
      seen.set(token.id, { at, center: to });
      const before = previous.current.get(token.id);
      if (!before || before.at === at) return;
      const own = ownMoves.current.get(token.id);
      if (own && Math.hypot(own.x - to.x, own.y - to.y) < 1) {
        ownMoves.current.delete(token.id);
        return;
      }
      if (Math.hypot(before.center.x - to.x, before.center.y - to.y) > 1) {
        fresh.push({
          key: ++trailKey.current,
          id: token.id,
          from: before.center,
          to,
          r: (Math.min(box.w, box.h) / 2) * 0.9,
          color: token.color,
          start: started,
        });
      }
    });
    previous.current = seen;
    if (fresh.length) setTrails((list) => [...list, ...fresh]);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [signature]);

  useEffect(() => {
    if (!trails.length) return;
    let frame = 0;
    const tick = () => {
      const t = performance.now();
      setNow(t);
      setTrails((list) => {
        const alive = list.filter((trail) => t - trail.start < TRAIL_MS);
        return alive.length === list.length ? list : alive;
      });
      frame = requestAnimationFrame(tick);
    };
    frame = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(frame);
  }, [trails.length]);

  const startDrag = (event: React.PointerEvent<SVGGElement>, index: number) => {
    event.stopPropagation();
    const token = tokens[index];
    const svg = (event.currentTarget.ownerSVGElement ?? event.currentTarget) as SVGSVGElement;
    const spanW = Math.max(1, token.span_w || 1);
    const spanH = Math.max(1, token.span_h || 1);
    const startX = event.clientX;
    const startY = event.clientY;
    let last: TokenMove | null = null;
    const toLocal = (ev: PointerEvent) => {
      const point = svg.createSVGPoint();
      point.x = ev.clientX;
      point.y = ev.clientY;
      const matrix = svg.getScreenCTM();
      return matrix ? point.matrixTransform(matrix.inverse()) : null;
    };
    const move = (ev: PointerEvent) => {
      if (!last && Math.hypot(ev.clientX - startX, ev.clientY - startY) < 3) return;
      const local = toLocal(ev);
      if (!local) return;
      if (snapped && mapGrid) {
        const col = Math.max(0, Math.min(mapGrid.cols - spanW, Math.floor((local.x - mapGrid.origin_x) / mapGrid.cell_w)));
        const row = Math.max(0, Math.min(mapGrid.rows - spanH, Math.floor((local.y - mapGrid.origin_y) / mapGrid.cell_h)));
        last = { col, row, x: local.x / bgW, y: local.y / bgH };
      } else {
        const box = boxes[index];
        last = {
          col: token.col,
          row: token.row,
          x: Math.max(0, Math.min(1, (local.x - box.w / 2) / bgW)),
          y: Math.max(0, Math.min(1, (local.y - box.h / 2) / bgH)),
        };
      }
      setDrag({ index, pos: last });
    };
    const up = () => {
      window.removeEventListener('pointermove', move);
      window.removeEventListener('pointerup', up);
      window.removeEventListener('pointercancel', up);
      setDrag(null);
      if (!last) return;
      ownMoves.current.set(token.id, center(boxOf(token, last, bgW, bgH, mapGrid, snapped)));
      onTokenMove?.(index, last);
    };
    window.addEventListener('pointermove', move);
    window.addEventListener('pointerup', up);
    window.addEventListener('pointercancel', up);
  };

  return (
    <g>
      {trails.map((trail) => {
        const t = Math.min(1, Math.max(0, (now - trail.start) / TRAIL_MS));
        const ease = 1 - Math.pow(1 - Math.min(1, t * 2.5), 3);
        const ghost = { x: trail.from.x + (trail.to.x - trail.from.x) * ease, y: trail.from.y + (trail.to.y - trail.from.y) * ease };
        return (
          <g key={trail.key} className="pointer-events-none">
            <line
              x1={trail.from.x}
              y1={trail.from.y}
              x2={trail.to.x}
              y2={trail.to.y}
              stroke={trail.color}
              strokeOpacity={0.55 * (1 - t)}
              strokeWidth={Math.max(2, trail.r * 0.25)}
              strokeLinecap="round"
              strokeDasharray={`${trail.r * 0.5} ${trail.r * 0.35}`}
            />
            <circle cx={trail.from.x} cy={trail.from.y} r={trail.r} fill={trail.color} fillOpacity={0.18 * (1 - t)} />
            <circle cx={ghost.x} cy={ghost.y} r={trail.r} fill={trail.color} fillOpacity={0.3 * (1 - t)} />
          </g>
        );
      })}
      {tokens.map((token, index) => {
        const dragging = drag?.index === index;
        const box = dragging ? boxOf(token, drag!.pos, bgW, bgH, mapGrid, snapped) : boxes[index];
        return (
          <g
            key={token.id}
            data-token={token.id}
            style={{ cursor: editable ? (dragging ? 'grabbing' : 'grab') : 'default' }}
            onPointerDown={editable ? (event) => startDrag(event, index) : undefined}
          >
            {dragging ? <TokenShape token={token} box={boxes[index]} opacity={0.3} /> : null}
            <TokenShape token={token} box={box} />
          </g>
        );
      })}
    </g>
  );
}

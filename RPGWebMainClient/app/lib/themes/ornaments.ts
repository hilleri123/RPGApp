// Орнаменты тем: SVG рисуются кодом и уходят в CSS как background-image. Фон не ловит мышь и не
// двигает вёрстку, поэтому на работу экранов тема не влияет.

const round = (v: number) => Math.round(v * 10) / 10;
const polar = (cx: number, cy: number, r: number, a: number) => `${round(cx + r * Math.cos(a))} ${round(cy + r * Math.sin(a))}`;
const line = (d: string, width = 2, extra = '') => `<path d="${d}" fill="none" stroke-width="${width}" stroke-linecap="round" stroke-linejoin="round" ${extra}/>`;
const ring = (cx: number, cy: number, r: number, width = 2) => `<circle cx="${cx}" cy="${cy}" r="${r}" fill="none" stroke-width="${width}"/>`;
const dot = (cx: number, cy: number, r: number) => `<circle cx="${cx}" cy="${cy}" r="${r}" stroke="none" fill="currentColor"/>`;

function gear(cx: number, cy: number, r: number, teeth: number, width = 2.5): string {
  const points: string[] = [];
  const step = (Math.PI * 2) / teeth;
  for (let i = 0; i < teeth; i++) {
    const a = i * step;
    for (const [k, at] of [[0.82, 0], [0.82, 0.22], [1, 0.32], [1, 0.68], [0.82, 0.78]] as const) {
      points.push(polar(cx, cy, r * k, a + step * at));
    }
  }
  const spokes = [0, 1, 2, 3].map((i) => {
    const a = (Math.PI / 2) * i + 0.4;
    return line(`M${polar(cx, cy, r * 0.22, a)}L${polar(cx, cy, r * 0.56, a)}`, width);
  }).join('');
  return `<path d="M${points.join('L')}Z" fill="none" stroke-width="${width}" stroke-linejoin="round"/>`
    + ring(cx, cy, round(r * 0.58), width) + ring(cx, cy, round(r * 0.2), width) + spokes;
}

const leaf = (x: number, y: number, size: number, angle: number) =>
  `<g transform="translate(${x} ${y}) rotate(${angle}) scale(${size})"><path d="M0 0C4-7 14-8 22 0C14 8 4 7 0 0Z" fill="currentColor" fill-opacity=".35" stroke-width="1.4"/><path d="M0 0H19" fill="none" stroke-width="1"/></g>`;

const petals = (cx: number, cy: number, r: number, n: number, width = 2) =>
  Array.from({ length: n }, (_, i) => {
    const a = (Math.PI * 2 * i) / n;
    const s = Math.PI / n;
    return line(`M${cx} ${cy}Q${polar(cx, cy, r * 0.75, a - s)} ${polar(cx, cy, r, a)}Q${polar(cx, cy, r * 0.75, a + s)} ${cx} ${cy}`, width);
  }).join('');

export interface Ornament {
  /** Верхний левый угол, поле 120×120. Остальные углы — его отражения. */
  corner: string;
  /** Знак темы для фона, поле 240×240. */
  mark: string;
  /** Знак открытых игрокам контейнеров, поле 96×96. */
  open: string;
  /** Знак скрытых контейнеров, поле 96×96. */
  hidden: string;
}

const eye = (cx: number, cy: number, w: number, width = 3) =>
  line(`M${cx - w} ${cy}Q${cx} ${cy - w * 0.95} ${cx + w} ${cy}Q${cx} ${cy + w * 0.95} ${cx - w} ${cy}Z`, width)
  + ring(cx, cy, round(w * 0.4), width) + dot(cx, cy, round(w * 0.16));

const lock = (body: string) => line('M32 44V32a16 16 0 0 1 32 0v12', 4) + body;

export const ORNAMENTS = {
  gears: {
    corner: gear(30, 30, 26, 12) + gear(75, 18, 17, 9, 2) + gear(19, 76, 15, 8, 2) + line('M92 5H116M5 92V116', 4) + dot(104, 5, 3.5) + dot(5, 104, 3.5),
    mark: gear(100, 130, 84, 16, 5) + gear(192, 58, 40, 10, 4),
    open: gear(48, 48, 40, 10, 4),
    hidden: lock(gear(48, 64, 26, 9, 4)),
  },
  tracery: {
    corner: line('M4 116V40Q4 4 40 4H116', 3) + line('M12 108V46Q14 14 46 12H108', 1.5)
      + petals(36, 36, 22, 4) + ring(36, 36, 24, 1.5)
      + line('M70 12Q72 30 88 34Q76 38 74 54M12 70Q30 72 34 88Q38 76 54 74', 2) + dot(92, 34, 2.5) + dot(34, 92, 2.5),
    mark: ring(120, 120, 104, 4) + ring(120, 120, 90, 2) + petals(120, 120, 88, 12, 3) + ring(120, 120, 30, 3) + petals(120, 120, 28, 6, 2),
    open: line('M16 88V44Q18 20 48 8Q78 20 80 44V88Z', 4) + line('M48 8V88M16 52H80', 3),
    hidden: line('M12 34Q30 26 36 40Q42 32 48 34Q54 32 60 40Q66 26 84 34Q86 52 76 62Q66 54 60 66Q54 60 48 74Q42 60 36 66Q30 54 20 62Q10 52 12 34Z', 4),
  },
  vines: {
    corner: line('M4 118Q8 62 34 38Q62 10 118 4', 2.5) + line('M34 38Q46 50 40 64Q32 74 24 64', 2)
      + leaf(12, 84, 1, -20) + leaf(20, 60, 1.1, 30) + leaf(50, 24, 1.1, 60) + leaf(80, 11, 1, 25) + leaf(8, 104, 0.8, 10) + leaf(100, 6, 0.8, 50),
    mark: line('M120 14C196 62 206 150 120 206C34 150 44 62 120 14Z', 5) + line('M120 40V232', 5)
      + [70, 102, 134, 166].map((y, i) => {
        const w = [34, 48, 50, 34][i];
        return line(`M120 ${y + 18}Q${120 - w / 2} ${y + 8} ${120 - w} ${y - 10}M120 ${y + 18}Q${120 + w / 2} ${y + 8} ${120 + w} ${y - 10}`, 3);
      }).join(''),
    open: line('M48 90V44M48 62Q34 58 28 46M48 56Q62 52 68 40', 4) + ring(48, 32, 24, 4),
    hidden: leaf(16, 78, 2.6, -45) + leaf(30, 86, 2.2, -80),
  },
  tentacles: {
    corner: line('M4 118Q0 60 30 34Q58 10 82 24Q98 36 86 50Q74 58 68 46', 4) + line('M118 4Q88 0 74 8', 3)
      + [[9, 96], [13, 76], [22, 57], [35, 42], [50, 32], [66, 28]].map(([x, y]) => ring(x + 6, y + 4, 2.6, 1.6)).join(''),
    mark: eye(120, 120, 104, 5) + [0, 1, 2, 3, 4, 5].map((i) => line(`M${polar(120, 120, 84, i * 1.05 + 0.5)}Q${polar(120, 120, 112, i * 1.05 + 0.8)} ${polar(120, 120, 104, i * 1.05 + 1.1)}`, 4)).join(''),
    open: eye(48, 48, 40, 4),
    hidden: line('M10 48Q48 84 86 48M22 62L14 74M40 70L37 84M58 70L61 84M74 62L82 74', 4),
  },
  circuits: {
    corner: line('M4 116V28L28 4H116', 3) + line('M16 116V52L52 16H84L96 28', 1.6) + line('M30 116V76L46 60M116 40H76L62 54', 1.6)
      + ring(98, 30, 4) + ring(48, 58, 4) + ring(60, 56, 4) + dot(16, 116, 3) + dot(116, 40, 3),
    mark: [0, 1, 2].map((i) => {
      const r = 104 - i * 30;
      return `<path d="M${Array.from({ length: 6 }, (_, k) => polar(120, 120, r, (Math.PI / 3) * k + Math.PI / 6)).join('L')}Z" fill="none" stroke-width="${5 - i}"/>`;
    }).join('') + line('M120 16V44M120 196V224M30 68L54 82M210 68L186 82M30 172L54 158M210 172L186 158', 4),
    open: line('M12 72V32L28 16H84V64L68 80H12M28 48H68M48 32V64', 4),
    hidden: lock(line('M24 44H72V84H24ZM48 58V70', 4)),
  },
  deco: {
    corner: [28, 44, 60, 76].map((r) => line(`M${r} 4A${r} ${r} 0 0 1 4 ${r}`, r === 76 ? 3 : 1.6)).join('')
      + [0.26, 0.52, 0.785, 1.05, 1.31].map((a) => line(`M${polar(4, 4, 28, a)}L${polar(4, 4, 76, a)}`, 1.4)).join('')
      + line('M84 4H116M4 84V116M88 12H108M12 88V108', 2.5),
    mark: ring(100, 100, 70, 7) + line('M150 150L218 218', 14) + line('M62 84Q76 58 104 56', 4),
    open: ring(40, 40, 26, 5) + line('M59 59L84 84', 8),
    hidden: line('M16 60H80M26 60L32 30Q48 38 64 30L70 60M22 72Q34 84 44 72M52 72Q62 84 74 72M44 72H52', 4),
  },
} as const satisfies Record<string, Ornament>;

export type OrnamentName = keyof typeof ORNAMENTS;

const url = (svg: string) => `url("data:image/svg+xml,${encodeURIComponent(svg)}")`;

function image(body: string, size: number, color: string, opacity: number, flip = ''): string {
  return url(
    `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${size} ${size}" width="${size}" height="${size}">`
    + `<g color="${color}" stroke="${color}" opacity="${opacity}" transform="${flip}">${body}</g></svg>`,
  );
}

export function ornamentVars(name: OrnamentName, color: string): Record<string, string> {
  const { corner, mark, open, hidden } = ORNAMENTS[name];
  return {
    '--theme-corner-tl': image(corner, 120, color, 0.5),
    '--theme-corner-tr': image(corner, 120, color, 0.5, 'translate(120 0) scale(-1 1)'),
    '--theme-corner-bl': image(corner, 120, color, 0.5, 'translate(0 120) scale(1 -1)'),
    '--theme-corner-br': image(corner, 120, color, 0.5, 'translate(120 120) scale(-1 -1)'),
    '--theme-mark': image(mark, 240, color, 0.07),
    '--theme-open': image(open, 96, color, 0.45),
    '--theme-hidden': image(hidden, 96, color, 0.45),
  };
}

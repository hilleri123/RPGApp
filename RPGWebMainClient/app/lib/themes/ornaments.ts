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

const rays = (cx: number, cy: number, from: number, to: number, n: number, width: number, turn = 0) =>
  Array.from({ length: n }, (_, i) => {
    const a = (Math.PI * 2 * i) / n + turn;
    return line(`M${polar(cx, cy, from, a)}L${polar(cx, cy, to, a)}`, width);
  }).join('');

const snowflake = (cx: number, cy: number, r: number, width: number) =>
  Array.from({ length: 6 }, (_, i) => {
    const a = (Math.PI / 3) * i + Math.PI / 6;
    const twigs = [0.45, 0.7].map((k) => {
      const [x, y] = polar(cx, cy, r * k, a).split(' ').map(Number);
      const long = r * (0.95 - k) * 0.6;
      return line(`M${polar(x, y, long, a - 0.9)}L${x} ${y}L${polar(x, y, long, a + 0.9)}`, width);
    }).join('');
    return line(`M${cx} ${cy}L${polar(cx, cy, r, a)}`, width) + twigs;
  }).join('');

/** Еловая ветка от точки под углом a. */
function fir(x: number, y: number, long: number, a: number, needles: number): string {
  const out = [line(`M${x} ${y}L${polar(x, y, long, a)}`, 2)];
  for (let i = 1; i <= needles; i++) {
    const k = i / (needles + 1);
    const [px, py] = polar(x, y, long * k, a).split(' ').map(Number);
    const size = 20 * (1 - k * 0.5);
    out.push(line(`M${polar(px, py, size, a - 0.65)}L${px} ${py}L${polar(px, py, size, a + 0.65)}`, 1.6));
  }
  return out.join('');
}

const bauble = (cx: number, top: number, cy: number, r: number) =>
  line(`M${cx} ${top}V${cy - r - 3}M${cx - 3} ${cy - r - 1.5}H${cx + 3}`, 1.6) + ring(cx, cy, r, 2)
  + line(`M${cx - r} ${cy}Q${cx} ${cy + r * 0.7} ${cx + r} ${cy}`, 1.4);

const waves = (x: number, y: number, n: number, step: number, width: number) =>
  line(`M${x} ${y}q${step / 2} ${-step / 2} ${step} 0${`t${step} 0`.repeat(n - 1)}`, width);

/** Тыква с вырезанным лицом, поле 240×240. */
const pumpkin = (width: number) =>
  line('M120 66Q78 36 40 82Q10 136 50 188Q82 216 120 202Q158 216 190 188Q230 136 200 82Q162 36 120 66Z', width)
  + line('M120 66Q116 40 142 26', width) + line('M78 60Q52 130 82 206M162 60Q188 130 158 206', width * 0.6)
  + line('M74 122L92 94L108 122ZM132 122L148 94L166 122Z', width)
  + line('M66 146L86 158L98 148L112 164L128 164L142 148L154 158L174 146Q160 192 120 190Q80 192 66 146Z', width);

const heart = (cx: number, cy: number, size: number, width: number, fill = 0) =>
  `<path transform="translate(${cx} ${cy}) scale(${size})" d="M0 10C-17 -2 -10 -14 0 -5C10 -14 17 -2 0 10Z" fill="currentColor" fill-opacity="${fill}" stroke-width="${round(width / size)}" stroke-linejoin="round"/>`;

const flower = (cx: number, cy: number, r: number, width: number, turn = 0) =>
  Array.from({ length: 5 }, (_, i) => {
    const a = (Math.PI * 2 * i) / 5 + turn;
    const tip = 0.5;
    return `<path d="M${cx} ${cy}C${polar(cx, cy, r * 0.8, a - tip * 1.3)} ${polar(cx, cy, r * 1.15, a - tip * 0.6)} ${polar(cx, cy, r * 0.94, a)}C${polar(cx, cy, r * 1.15, a + tip * 0.6)} ${polar(cx, cy, r * 0.8, a + tip * 1.3)} ${cx} ${cy}Z" fill="currentColor" fill-opacity=".18" stroke-width="${width}" stroke-linejoin="round"/>`;
  }).join('') + dot(cx, cy, round(r * 0.16));

/** Гирлянда флажков по дуге через угол. */
function bunting(): string {
  const at = (t: number): [number, number] => {
    const s = 1 - t;
    return [round(s * s * 116 + 2 * s * t * 26 + t * t * 5), round(s * s * 5 + 2 * s * t * 26 + t * t * 116)];
  };
  const flags = Array.from({ length: 7 }, (_, i) => {
    const [a, b] = [at(i / 7 + 0.025), at((i + 1) / 7 - 0.025)];
    const [mx, my] = [(a[0] + b[0]) / 2, (a[1] + b[1]) / 2];
    const [dx, dy] = [b[0] - a[0], b[1] - a[1]];
    const long = Math.hypot(dx, dy) || 1;
    const tip = `${round(mx + (dy / long) * 17)} ${round(my - (dx / long) * 17)}`;
    return `<path d="M${a.join(' ')}L${tip}L${b.join(' ')}Z" fill="currentColor" fill-opacity="${i % 2 ? 0 : 0.35}" stroke-width="1.6" stroke-linejoin="round"/>`;
  }).join('');
  return line('M116 5Q26 26 5 116', 2) + flags;
}

const burst = (cx: number, cy: number, r: number, n: number, width: number) =>
  rays(cx, cy, r * 0.3, r * 0.78, n, width) + rays(cx, cy, r * 0.5, r * 0.6, n, width, Math.PI / n)
  + Array.from({ length: n }, (_, i) => {
    const [x, y] = polar(cx, cy, r * 0.94, (Math.PI * 2 * i) / n).split(' ').map(Number);
    return dot(x, y, round(width * 1.1));
  }).join('');

/** Паутина в углу: нити из угла и провисшие между ними дуги. */
function cobweb(): string {
  const angles = [0.03, 0.42, 0.785, 1.15, 1.54];
  const arcs = [26, 46, 68, 92].map((r) => {
    const start = polar(3, 3, r, angles[0]);
    return line(`M${start}${angles.slice(1).map((a, i) => `Q${polar(3, 3, r * 0.8, (a + angles[i]) / 2)} ${polar(3, 3, r, a)}`).join('')}`, 1.5);
  }).join('');
  return angles.map((a) => line(`M3 3L${polar(3, 3, 112, a)}`, 1.7)).join('') + arcs;
}

const spider = (cx: number, cy: number) =>
  dot(cx, cy, 5) + dot(cx, cy - 6, 3)
  + [-1, 1].map((s) => line(`M${cx + 4 * s} ${cy - 3}q${6 * s} -8 ${10 * s} -3M${cx + 5 * s} ${cy}q${7 * s} -4 ${11 * s} 3M${cx + 4 * s} ${cy + 3}q${6 * s} 2 ${8 * s} 9`, 1.5)).join('');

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
  fir: {
    corner: fir(3, 5, 112, 0.05, 6) + fir(5, 3, 112, Math.PI / 2 - 0.05, 6) + fir(6, 6, 56, Math.PI / 4, 3)
      + bauble(66, 10, 36, 8) + bauble(28, 60, 86, 7) + bauble(94, 8, 24, 5),
    mark: snowflake(120, 120, 106, 6),
    open: line('M48 12L66 36H57L74 60H62L82 82H14L34 60H22L39 36H30Z', 4) + line('M48 82V92', 5) + dot(48, 9, 4.5),
    hidden: line('M16 46H80V88H16ZM10 30H86V46H10ZM48 30V88', 4) + line('M48 30Q26 4 22 18Q22 29 48 30Q74 29 74 18Q70 4 48 30', 3.5),
  },
  seaside: {
    corner: ring(34, 34, 14, 2.5) + rays(34, 34, 19, 30, 8, 2.2) + rays(34, 34, 19, 25, 8, 1.6, Math.PI / 8)
      + waves(70, 10, 3, 15, 2.2) + waves(76, 20, 2, 15, 1.6)
      + `<g transform="matrix(0 1 1 0 0 0)">${waves(70, 10, 3, 15, 2.2)}${waves(76, 20, 2, 15, 1.6)}</g>`,
    mark: ring(120, 100, 44, 6) + rays(120, 100, 58, 86, 12, 6)
      + waves(20, 196, 5, 40, 6) + waves(40, 218, 4, 40, 5),
    open: ring(48, 48, 15, 4) + rays(48, 48, 24, 38, 8, 4),
    hidden: line('M24 56a24 24 0 0 1 48 0', 4) + line('M48 14V22M16 28L23 34M80 28L73 34', 4) + waves(12, 66, 4, 18, 4) + waves(21, 80, 3, 18, 4),
  },
  cobweb: {
    corner: cobweb() + line('M64 64L90 82', 1.4) + spider(92, 90),
    mark: pumpkin(6),
    open: `<g transform="translate(3 3) scale(.375)">${pumpkin(10)}</g>`,
    hidden: line('M22 86V42a26 26 0 0 1 52 0V86L65 76L56 86L48 76L40 86L31 76Z', 4) + dot(39, 44, 4) + dot(57, 44, 4) + ring(48, 58, 4, 3),
  },
  hearts: {
    corner: heart(32, 32, 1.7, 2.4, 0.2) + heart(32, 31, 0.9, 1.6) + line('M58 24Q74 4 92 12T116 8M24 58Q4 74 12 92T8 116', 2)
      + heart(76, 22, 0.55, 1.6, 0.4) + heart(102, 20, 0.45, 1.6, 0.4) + heart(20, 78, 0.55, 1.6, 0.4) + heart(20, 104, 0.45, 1.6, 0.4),
    mark: heart(120, 128, 8.4, 6) + heart(120, 124, 5.8, 4) + line('M18 196L58 168M182 82L222 54M222 54L200 54M222 54L214 76M18 196L38 200M18 196L20 176', 5),
    open: heart(48, 52, 3.1, 4),
    hidden: line('M12 26H84V76H12ZM12 26L48 54L84 26', 4) + heart(48, 54, 0.95, 3, 0.8),
  },
  blossom: {
    corner: line('M4 116Q12 66 36 40Q62 12 116 5', 2.4) + line('M24 58Q36 66 38 80M66 18Q70 32 84 36', 1.7)
      + flower(38, 36, 21, 1.7, 0.3) + flower(84, 15, 13, 1.5, 1) + flower(15, 82, 13, 1.5, 0.6)
      + leaf(40, 78, 0.7, 60) + leaf(84, 35, 0.7, 20) + dot(108, 12, 3) + dot(12, 108, 3) + dot(60, 40, 2.4) + dot(42, 60, 2.4),
    mark: flower(120, 124, 104, 5, -Math.PI / 2) + ring(120, 124, 26, 4),
    open: line('M26 22Q24 60 48 60Q72 60 70 22L58 36L48 18L38 36Z', 4) + line('M48 60V90M48 86Q30 84 26 68M48 86Q66 84 70 68', 4),
    hidden: line('M48 14Q30 34 36 52Q42 60 48 60Q54 60 60 52Q66 34 48 14ZM48 60V90M48 88Q24 82 20 52Q40 62 48 88Q56 62 76 52Q72 82 48 88', 4),
  },
  fireworks: {
    corner: bunting() + burst(22, 22, 17, 8, 1.6) + dot(48, 12, 2) + dot(12, 48, 2),
    mark: burst(104, 134, 92, 14, 6) + burst(196, 52, 38, 8, 4),
    open: line('M48 12Q74 12 74 38Q74 56 52 66H44Q22 56 22 38Q22 12 48 12ZM44 66L40 73H56L52 66M48 73Q38 82 50 92', 4) + line('M34 34Q36 25 44 22', 3),
    hidden: line('M10 36Q30 24 48 38Q66 24 86 36Q92 68 66 70Q54 70 48 56Q42 70 30 70Q4 68 10 36Z', 4) + line('M24 48Q32 40 40 50Q30 56 24 48ZM72 48Q64 40 56 50Q66 56 72 48Z', 3),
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

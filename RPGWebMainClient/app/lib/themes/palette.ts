// Палитра темы. Экраны раскрашены ступенями gray/zinc и blue/indigo из Tailwind, а те читают
// CSS-переменные (tailwind.config.ts). Тема меняет только оттенок: яркость каждой ступени остаётся
// прежней, поэтому контраст текста в любой теме ровно такой же, как в обычной.

export const STEPS = [50, 100, 200, 300, 400, 500, 600, 700, 800, 900, 950] as const;

type Ramp = readonly string[];

/** Исходные ступени Tailwind 3: по ним же стоят значения по умолчанию в tailwind.config.ts. */
export const TAILWIND = {
  gray: ['#f9fafb', '#f3f4f6', '#e5e7eb', '#d1d5db', '#9ca3af', '#6b7280', '#4b5563', '#374151', '#1f2937', '#111827', '#030712'],
  zinc: ['#fafafa', '#f4f4f5', '#e4e4e7', '#d4d4d8', '#a1a1aa', '#71717a', '#52525b', '#3f3f46', '#27272a', '#18181b', '#09090b'],
  blue: ['#eff6ff', '#dbeafe', '#bfdbfe', '#93c5fd', '#60a5fa', '#3b82f6', '#2563eb', '#1d4ed8', '#1e40af', '#1e3a8a', '#172554'],
  indigo: ['#eef2ff', '#e0e7ff', '#c7d2fe', '#a5b4fc', '#818cf8', '#6366f1', '#4f46e5', '#4338ca', '#3730a3', '#312e81', '#1e1b4b'],
} as const satisfies Record<string, Ramp>;

export type RampName = keyof typeof TAILWIND;
type Rgb = [number, number, number];

export function hexToRgb(hex: string): Rgb {
  return [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16)) as Rgb;
}

/** Относительная яркость по WCAG. */
export function luminance([r, g, b]: Rgb): number {
  const [x, y, z] = [r, g, b].map((v) => {
    const c = v / 255;
    return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * x + 0.7152 * y + 0.0722 * z;
}

export function contrast(a: Rgb, b: Rgb): number {
  const [x, y] = [luminance(a), luminance(b)].sort((m, n) => n - m);
  return (x + 0.05) / (y + 0.05);
}

function hslToRgb(h: number, s: number, l: number): Rgb {
  const a = s * Math.min(l, 1 - l);
  return [0, 8, 4].map((n) => {
    const k = (n + h / 30) % 12;
    return Math.round(255 * (l - a * Math.max(-1, Math.min(k - 3, 9 - k, 1))));
  }) as Rgb;
}

/** Цвет нужного оттенка с яркостью образца. */
function sameLight(hue: number, saturation: number, sample: Rgb): Rgb {
  const target = luminance(sample);
  let low = 0;
  let high = 1;
  for (let i = 0; i < 24; i++) {
    const mid = (low + high) / 2;
    if (luminance(hslToRgb(hue, saturation, mid)) < target) low = mid;
    else high = mid;
  }
  return hslToRgb(hue, saturation, high);
}

export interface Tint {
  hue: number;
  /** 0…1 */
  saturation: number;
}

export function tintRamp(name: RampName, { hue, saturation }: Tint): Rgb[] {
  return TAILWIND[name].map((hex) => sameLight(hue, saturation, hexToRgb(hex)));
}

const hslVar = ([r, g, b]: Rgb): string => {
  const [x, y, z] = [r / 255, g / 255, b / 255];
  const max = Math.max(x, y, z);
  const min = Math.min(x, y, z);
  const l = (max + min) / 2;
  const d = max - min;
  const s = d === 0 ? 0 : d / (1 - Math.abs(2 * l - 1));
  const h = d === 0 ? 0 : max === x ? ((y - z) / d + 6) % 6 : max === y ? (z - x) / d + 2 : (x - y) / d + 4;
  return `${Math.round(h * 60)} ${Math.round(s * 100)}% ${Math.round(l * 100)}%`;
};

/** CSS-переменные темы: ступени Tailwind и цвета компонентов shadcn. */
export function paletteVars(neutral: Tint, accent: Tint): Record<string, string> {
  const vars: Record<string, string> = {};
  const ramps: Record<RampName, Rgb[]> = {
    gray: tintRamp('gray', neutral),
    zinc: tintRamp('zinc', neutral),
    blue: tintRamp('blue', accent),
    indigo: tintRamp('indigo', accent),
  };
  for (const [name, ramp] of Object.entries(ramps)) {
    ramp.forEach((rgb, i) => { vars[`--tw-${name}-${STEPS[i]}`] = rgb.join(' '); });
  }
  const { gray, blue } = ramps;
  const step = (ramp: Rgb[], s: (typeof STEPS)[number]) => hslVar(ramp[STEPS.indexOf(s)]);
  Object.assign(vars, {
    '--theme-deep': gray[STEPS.indexOf(950)].join(' '),
    '--background': step(gray, 900),
    '--card': step(gray, 800),
    '--popover': step(gray, 800),
    '--secondary': step(gray, 700),
    '--muted': step(gray, 700),
    '--muted-foreground': step(gray, 400),
    '--accent': step(gray, 700),
    '--border': step(gray, 700),
    '--input': step(gray, 600),
    '--primary': step(blue, 600),
    '--primary-foreground': '0 0% 100%',
    '--ring': step(blue, 500),
  });
  return vars;
}

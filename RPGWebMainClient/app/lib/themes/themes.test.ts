// Запуск: npx tsx --test app/lib/themes/themes.test.ts
import assert from 'node:assert/strict';
import { test } from 'node:test';

import { THEMES, themeVars } from './index';
import { contrast, hexToRgb, STEPS, TAILWIND, type RampName } from './palette';

const rgb = (v: string) => v.split(' ').map(Number) as [number, number, number];

test('у тем разные id, имена и орнаменты', () => {
  for (const key of ['id', 'name', 'ornament'] as const) {
    assert.equal(new Set(THEMES.map((t) => t[key])).size, THEMES.length, key);
  }
  for (const t of THEMES) assert.match(t.id, /^[a-z0-9_-]{1,32}$/, 'такой id примет сервер');
});

test('контраст в теме не хуже обычного', () => {
  // Пары, на которых стоят экраны: текст на фоне и белое на кнопке.
  const pairs: [RampName, number, RampName, number][] = [
    ['gray', 400, 'gray', 900], ['gray', 300, 'gray', 800], ['gray', 200, 'gray', 700], ['gray', 500, 'gray', 900],
    ['blue', 400, 'gray', 900], ['indigo', 300, 'gray', 800], ['zinc', 400, 'zinc', 900],
  ];
  const plain = (name: RampName, step: number) => hexToRgb(TAILWIND[name][STEPS.indexOf(step as never)]);
  for (const t of THEMES) {
    const vars = themeVars(t);
    const themed = (name: RampName, step: number) => rgb(vars[`--tw-${name}-${step}`]);
    for (const [a, as, b, bs] of pairs) {
      const now = contrast(themed(a, as), themed(b, bs));
      const was = contrast(plain(a, as), plain(b, bs));
      assert.ok(now > was * 0.95, `${t.id}: ${a}-${as} на ${b}-${bs} ${now.toFixed(2)} вместо ${was.toFixed(2)}`);
    }
    const white: [number, number, number] = [255, 255, 255];
    assert.ok(contrast(white, themed('blue', 600)) > 4.5, `${t.id}: белое на кнопке`);
  }
});

test('цвета объектов внутри темы различимы', () => {
  for (const t of THEMES) {
    const list = Object.entries(t.colors);
    for (const [i, [a, x]] of list.entries()) {
      for (const [b, y] of list.slice(i + 1)) {
        const [p, q] = [hexToRgb(x), hexToRgb(y)];
        const far = Math.hypot(p[0] - q[0], p[1] - q[1], p[2] - q[2]);
        assert.ok(far > 40, `${t.id}: ${a} и ${b} почти одного цвета`);
      }
    }
  }
});

import assert from 'node:assert/strict';
import { test } from 'node:test';
import { testTableWindows } from './testTableWindows';

const table = (n: number) => ({
  session_id: 's',
  created_at: '',
  players: Array.from({ length: n }, (_, i) => ({ user_id: `u${i}`, name: '', color: null, character_name: null })),
});

test('окна не вылезают за экран и у каждого игрока своё', () => {
  for (const screen of [{ left: 0, top: 0, width: 1920, height: 1040 }, { left: 1920, top: 25, width: 1280, height: 400 }]) {
    for (let n = 1; n <= 4; n++) {
      const windows = testTableWindows(table(n), screen);
      assert.equal(windows.length, n + 1);
      assert.equal(new Set(windows.map((w) => w.url)).size, n + 1);
      for (const w of windows) {
        assert.ok(w.left >= screen.left && w.left + w.width <= screen.left + screen.width);
        assert.ok(w.top >= screen.top && w.top + w.height <= screen.top + screen.height, `${n}: ${w.top}+${w.height}`);
      }
      if (n > 1) assert.equal(new Set(windows.slice(1).map((w) => w.top)).size, screen.height >= 500 ? n : 1);
    }
  }
});

test('мастер входит собой, игрок — подставным', () => {
  const [master, one] = testTableWindows(table(1), { left: 0, top: 0, width: 1000, height: 800 });
  assert.equal(master.url, '/session/s');
  assert.equal(one.url, '/session/s?test_player=u0');
});

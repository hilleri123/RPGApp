// Запуск (Node 22+): node --experimental-strip-types --test app/lib/mergeCard.test.ts
import assert from 'node:assert/strict';
import { test } from 'node:test';
// @ts-ignore: node требует расширение, сборка его не разрешает
import { mergeCard, same } from './mergeCard.ts';

const merged = (b: unknown, m: unknown, t: unknown) => {
  const out = mergeCard(b, m, t);
  assert.deepEqual(out.conflicts, []);
  return out.merged;
};

test('правка мастера и урон из игры остаются оба', () => {
  assert.deepEqual(
    merged({ name: 'Волк', data: { hp: 8, armor: 1 } }, { name: 'Вожак', data: { hp: 8, armor: 1 } },
      { name: 'Волк', data: { hp: 3, armor: 1 } }),
    { name: 'Вожак', data: { hp: 3, armor: 1 } });
});

test('одно поле изменили оба — спор, и решает мастер', () => {
  const sides = [{ data: { hp: 8 } }, { data: { hp: 6 } }, { data: { hp: 3 } }] as const;
  assert.deepEqual(mergeCard(...sides).conflicts, [{ path: 'data.hp', mine: 6, theirs: 3 }]);
  assert.deepEqual(mergeCard(...sides, { 'data.hp': 'theirs' }).merged, { data: { hp: 3 } });
  assert.deepEqual(mergeCard(...sides, { 'data.hp': 'mine' }).merged, { data: { hp: 6 } });
});

test('одинаковая правка с двух сторон — не спор', () => {
  assert.deepEqual(merged({ a: 1 }, { a: 2 }, { a: 2 }), { a: 2 });
});

test('теги: добавленные и снятые складываются', () => {
  assert.deepEqual(merged({ tags: ['a', 'b'] }, { tags: ['a', 'b', 'mine'] }, { tags: ['b', 'game'] }),
    { tags: ['b', 'mine', 'game'] });
});

test('вещи: мастер добавил одну, игра забрала другую', () => {
  const [sword, shield, rope] = ['меч', 'щит', 'верёвка'].map((item_id) => ({ item_id }));
  assert.deepEqual(merged([sword, shield], [sword, shield, rope], [shield]), [shield, rope]);
  assert.deepEqual(merged([sword, shield], [shield], [sword, shield, rope]), [shield, rope]);
});

test('сцены: новая без id остаётся, соседняя меняется в игре', () => {
  assert.deepEqual(
    merged([{ id: '1', name: 'А', n: 1 }], [{ id: '1', name: 'Б', n: 1 }, { name: 'Новая' }], [{ id: '1', name: 'А', n: 2 }]),
    [{ id: '1', name: 'Б', n: 2 }, { name: 'Новая' }]);
});

test('изменённое в игре и удалённое мастером — спор', () => {
  const sides = [[{ id: '1', n: 1 }, { id: '2' }], [{ id: '2' }], [{ id: '1', n: 2 }, { id: '2' }]] as const;
  assert.equal(mergeCard(...sides).conflicts.length, 1);
  assert.deepEqual(mergeCard(...sides, { '[1]': 'theirs' }).merged, [{ id: '2' }, { id: '1', n: 2 }]);
  assert.deepEqual(mergeCard(...sides, { '[1]': 'mine' }).merged, [{ id: '2' }]);
});

test('клетки и координаты не складываются по частям', () => {
  assert.equal(mergeCard({ xy: [1, 2] }, { xy: [3, 2] }, { xy: [1, 5] }).conflicts.length, 1);
  assert.equal(mergeCard({ box: [true, false] }, { box: [true, true] }, { box: [false, false] }).conflicts.length, 1);
});

test('пустота по-разному записанная — не правка', () => {
  assert.ok(same({ a: null, b: [] }, { a: '', c: undefined }));
  assert.deepEqual(merged({ story: null }, { story: '' }, { story: 'из игры' }), { story: 'из игры' });
});

test('убранное мастером поле правил не возвращается', () => {
  assert.deepEqual(merged({ data: { a: 1, b: 1 } }, { data: { b: 1 } }, { data: { a: 1, b: 2 } }), { data: { b: 2 } });
});

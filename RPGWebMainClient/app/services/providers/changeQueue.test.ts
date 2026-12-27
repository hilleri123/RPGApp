// Запуск: npx tsx --test app/services/providers/changeQueue.test.ts
import assert from 'node:assert/strict';
import { test } from 'node:test';

import { createChangeQueue, type ObjectBody } from './changeQueue';

const change = (version: number, op = 'upsert') => ({ object_type: 'npc', object_id: 'n1', op, version });
const body = (hp: number): ObjectBody[] => [{ object_type: 'npc', object_id: 'n1', body: { hp } }];
const quick = () => Promise.resolve();

test('медленный ответ на старый пакет не перекрывает новый', async () => {
  const seen: number[] = [];
  const answers: ((v: ObjectBody[]) => void)[] = [];
  const queue = createChangeQueue({
    read: () => new Promise((resolve) => answers.push(resolve)),
    apply: (_c, bodies) => seen.push(...bodies.map((b) => b.body.hp)),
    onLost: () => assert.fail('связь была'),
  });
  const first = queue.push([change(1)]);
  const second = queue.push([change(2)]);
  await new Promise((r) => setTimeout(r, 5));
  assert.equal(answers.length, 1, 'второй пакет ждёт первого');
  answers[0](body(10));
  await first;
  await new Promise((r) => setTimeout(r, 5));
  answers[1](body(5));
  await second;
  assert.deepEqual(seen, [10, 5]);
});

test('сбой дочитки повторяется, изменение не теряется', async () => {
  let tries = 0;
  const seen: number[] = [];
  const queue = createChangeQueue({
    read: async () => {
      if (++tries < 3) throw Object.assign(new Error('сеть'), { status: 0 });
      return body(7);
    },
    apply: (_c, bodies) => seen.push(...bodies.map((b) => b.body.hp)),
    onLost: () => assert.fail('рано сдались'),
    pause: quick,
  });
  await queue.push([change(3)]);
  assert.deepEqual(seen, [7]);
  await queue.push([change(3)]);
  assert.equal(tries, 3, 'та же версия второй раз не читается');
});

test('сервер молчит — просим переподключиться и версию не помечаем', async () => {
  let lost = 0;
  let fail = true;
  const seen: number[] = [];
  const queue = createChangeQueue({
    read: async () => {
      if (fail) throw Object.assign(new Error('502'), { status: 502 });
      return body(1);
    },
    apply: (_c, bodies) => seen.push(...bodies.map((b) => b.body.hp)),
    onLost: () => { lost += 1; },
    pause: quick,
  });
  await queue.push([change(1)]);
  assert.equal(lost, 1);
  assert.deepEqual(seen, []);
  fail = false;
  await queue.push([change(1)]);
  assert.deepEqual(seen, [1]);
});

test('после нового снимка старый пакет не применяется', async () => {
  let answer: (v: ObjectBody[]) => void = () => {};
  const seen: number[] = [];
  const queue = createChangeQueue({
    read: () => new Promise((resolve) => { answer = resolve; }),
    apply: (_c, bodies) => seen.push(...bodies.map((b) => b.body.hp)),
    onLost: () => assert.fail('связь была'),
  });
  const old = queue.push([change(1)]);
  await new Promise((r) => setTimeout(r, 5));
  queue.reset();
  answer(body(99));
  await old;
  assert.deepEqual(seen, []);
});

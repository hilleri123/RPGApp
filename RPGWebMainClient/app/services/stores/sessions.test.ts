// Запуск: npx tsx --test app/services/stores/sessions.test.ts
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { useSessionsStore } from './sessions';

test('изменённый персонаж виден и в списке игроков, и у самого игрока', () => {
  const hero = { id: 'c1', name: 'Бран', data: { hp: 20 } };
  const player = { user: { id: 'u1' }, character_id: 'c1', character: hero };
  const store = useSessionsStore.getState();
  store.setWsInit({
    msg_type: 'session_init', role: 'player', session: { id: 's1' }, players: [player], self_player: player,
  } as any, 'u1');

  store.applyObjectBatch(
    's1',
    [{ object_type: 'player_character', object_id: 'c1', op: 'upsert' }] as any,
    [{ object_type: 'player_character', object_id: 'c1', body: { ...hero, data: { hp: 12 } } }] as any,
    'u1',
  );

  const { selfPlayer, session } = useSessionsStore.getState().sessionsPlayer.s1 as any;
  assert.equal(session.players[0].character.data.hp, 12);
  assert.equal(selfPlayer.character.data.hp, 12);
});

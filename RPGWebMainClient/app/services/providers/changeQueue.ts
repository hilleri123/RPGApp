// Очередь журнала стола: пакеты object_changes применяются строго по одному, в порядке прихода.
// Раньше каждый пакет дочитывал тела сам по себе: ответ на старый пакет мог прийти позже нового и
// вернуть на экран прошлое, а одна неудачная дочитка теряла изменение до перезахода.

export type ObjectChange = { object_type: string; object_id: string; op: string; version?: number };
export type ObjectBody = { object_type: string; object_id: string; body: any };

interface ChangeQueueOptions {
  read: (ids: string) => Promise<ObjectBody[]>;
  apply: (changes: ObjectChange[], bodies: ObjectBody[]) => void;
  /** Сервер так и не ответил: проще подключиться заново и взять свежую зону. */
  onLost: () => void;
  pause?: (ms: number) => Promise<void>;
}

const CHUNK = 40;
const PAUSES = [500, 1000, 2000, 4000];

export function createChangeQueue({ read, apply, onLost, pause }: ChangeQueueOptions) {
  const sleep = pause ?? ((ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms)));
  let applied = new Map<string, number>();
  let generation = 0;
  let tail: Promise<void> = Promise.resolve();

  const run = async (changes: ObjectChange[], mine: number) => {
    // Журнал может прислать один объект несколько раз, а версию мы уже могли дочитать.
    // Тело берём один раз и только если оно новее. appeared приходит с версией 0: объект
    // только вошёл в зону, читаем всегда.
    const latest = new Map<string, ObjectChange>();
    for (const change of changes) {
      const key = `${change.object_type}:${change.object_id}`;
      if (change.op === 'gone') {
        applied.delete(key);
        latest.delete(key);
        continue;
      }
      const prev = latest.get(key);
      if (!prev || (Number(change.version) || 0) >= (Number(prev.version) || 0)) latest.set(key, change);
    }
    const need = [...latest.entries()].filter(([key, change]) => {
      const version = Number(change.version) || 0;
      return change.op === 'appeared' || version <= 0 || (applied.get(key) ?? 0) < version;
    });

    const bodies: ObjectBody[] = [];
    const versions: [string, number][] = [];
    for (let offset = 0; offset < need.length; offset += CHUNK) {
      const chunk = need.slice(offset, offset + CHUNK);
      const ids = chunk.map(([key]) => key).join(',');
      for (let attempt = 0; ; attempt++) {
        try {
          bodies.push(...((await read(ids)) ?? []));
          if (mine !== generation) return;
          for (const [key, change] of chunk) versions.push([key, Number(change.version) || 0]);
          break;
        } catch (e) {
          if (mine !== generation) return;
          const status = Number((e as { status?: number })?.status) || 0;
          if (status >= 400 && status < 500 && status !== 429) {
            // Отказ, а не сбой: повтор даст то же. Остальные объекты пакета применяем.
            console.error('object bodies refused', status, ids);
            break;
          }
          if (attempt >= PAUSES.length) {
            onLost();
            return;
          }
          await sleep(PAUSES[attempt]);
          if (mine !== generation) return;
        }
      }
    }
    apply(changes, bodies);
    for (const [key, version] of versions) {
      if (version > (applied.get(key) ?? 0)) applied.set(key, version);
    }
  };

  return {
    push(changes: ObjectChange[]): Promise<void> {
      const mine = generation;
      tail = tail
        .then(() => (mine === generation ? run(changes, mine) : undefined))
        .catch((e) => console.error('object changes failed', e));
      return tail;
    },
    /** Новый снимок зоны: прежние версии и недочитанные пакеты к нему не относятся. */
    reset() {
      generation += 1;
      applied = new Map();
      tail = Promise.resolve();
    },
  };
}

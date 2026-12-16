import { mergeCard, same, type CardConflict, type Side } from '@/app/lib/mergeCard';
import { ApiError } from '@/app/services/api/base';
import { askAboutConflicts } from '@/app/services/stores/cardConflicts';

const ATTEMPTS = 5;

type Answer = CardConflict & { side: Side };

export type CardBase = {
  payload: unknown;
  version: string | null | undefined;
  /** Что мастер уже ответил: правила могли не принять карточку, и её сохраняют ещё раз. */
  answers?: Answer[];
};

/** Мастер увидел расхождение и передумал сохранять. */
export class SaveCancelled extends Error {
  constructor() {
    super('Не сохранено: решите, чьи значения оставить.');
    this.name = 'SaveCancelled';
  }
}

/**
 * Сохранить карточку, не затерев то, что за это время изменила игра.
 *
 * Обычно хватает одного запроса. Сервер отвечает `stale_card`, если объект изменился после
 * открытия карточки: тогда правки мастера переносятся на свежую версию и отправляются снова.
 */
export async function saveCard<P extends object, R>(
  base: CardBase, mine: P, reread: () => Promise<CardBase>, send: (payload: P) => Promise<R>,
): Promise<{ result: R; base: CardBase }> {
  let payload = mine;
  let version = base.version;
  let answers = base.answers ?? [];
  for (let attempt = 1; ; attempt += 1) {
    try {
      const result = await send({ ...payload, card_version: version ?? null });
      // Карточка может остаться открытой. После переноса в ней нет того, что пришло из игры:
      // оставляем старую версию, чтобы следующее сохранение снова всё сверило.
      const saved = (result as { card_version?: string | null } | null)?.card_version;
      return { result, base: { payload: mine, version: payload === mine && saved ? saved : version, answers } };
    } catch (e) {
      if (!(e instanceof ApiError) || e.code !== 'stale_card' || attempt === ATTEMPTS) throw e;
    }
    const fresh = await reread();
    version = fresh.version;
    const { conflicts } = mergeCard(base.payload, mine, fresh.payload);
    const known = (c: CardConflict) =>
      answers.find((a) => a.path === c.path && same(a.mine, c.mine) && same(a.theirs, c.theirs));
    const open = conflicts.filter((c) => !known(c));
    const choice = open.length ? await askAboutConflicts(open) : {};
    if (!choice) throw new SaveCancelled();
    answers = conflicts.map((c) => known(c) ?? { ...c, side: choice[c.path] ?? 'mine' });
    const decided = Object.fromEntries(answers.map((a) => [a.path, a.side]));
    payload = mergeCard(base.payload, mine, fresh.payload, decided).merged;
  }
}

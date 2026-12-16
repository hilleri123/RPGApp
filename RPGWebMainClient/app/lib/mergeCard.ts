/**
 * Перенос правок мастера на объект, который за это время изменила игра.
 *
 * Три стороны: `base` — карточка, как её открыли; `mine` — как её оставил мастер;
 * `theirs` — что в игре сейчас. Изменено с одной стороны — берём эту сторону,
 * с обеих и по-разному — это спор, его решает мастер.
 */

export type Side = 'mine' | 'theirs';
export type CardConflict = { path: string; mine: unknown; theirs: unknown };

type Dict = Record<string, unknown>;

/** Внутри этих полей части связаны между собой: половина рисунка из двух версий бессмысленна. */
const WHOLE = new Set(['excalidraw_map_json', 'map_grid']);

const isDict = (v: unknown): v is Dict => typeof v === 'object' && v !== null && !Array.isArray(v);

/** Пусто в редакторе пишется по-разному: null, '', [], {} — это не правка. */
const isEmpty = (v: unknown): boolean =>
  v === null || v === undefined || v === ''
  || (Array.isArray(v) && v.length === 0)
  || (isDict(v) && Object.values(v).every((x) => x === undefined));

export function same(a: unknown, b: unknown): boolean {
  if (a === b || (isEmpty(a) && isEmpty(b))) return true;
  if (Array.isArray(a) && Array.isArray(b)) return a.length === b.length && a.every((x, i) => same(x, b[i]));
  if (isDict(a) && isDict(b)) return [...new Set([...Object.keys(a), ...Object.keys(b)])].every((k) => same(a[k], b[k]));
  return false;
}

const keyOf = (v: unknown): string | null => {
  if (!isDict(v)) return null;
  const id = v.item_id ?? v.id;
  return id === null || id === undefined || id === '' ? null : String(id);
};

const asList = (v: unknown): unknown[] | null => (Array.isArray(v) ? v : isEmpty(v) ? [] : null);
const distinctStrings = (list: unknown[]) =>
  list.every((x) => typeof x === 'string') && new Set(list).size === list.length;
const distinctKeys = (list: unknown[]) => {
  const keys = list.map(keyOf);
  return keys.every((k) => k !== null) && new Set(keys).size === keys.length;
};

export function mergeCard<T>(
  base: unknown, mine: T, theirs: unknown, decided: Record<string, Side> = {},
): { merged: T; conflicts: CardConflict[] } {
  const conflicts: CardConflict[] = [];

  const merge = (b: unknown, m: unknown, t: unknown, path: string, name: string): unknown => {
    if (same(m, t) || same(t, b)) return m;
    if (same(m, b)) return t;
    if (!WHOLE.has(name)) {
      if (isDict(m) && isDict(t)) return mergeDicts(isDict(b) ? b : {}, m, t, path);
      const [bl, ml, tl] = [asList(b), asList(m), asList(t)];
      if (bl && ml && tl) {
        if ([bl, ml, tl].every(distinctStrings)) {
          return [...ml.filter((x) => tl.includes(x) || !bl.includes(x)),
            ...tl.filter((x) => !ml.includes(x) && !bl.includes(x))];
        }
        // У только что добавленного мастером id ещё нет — это просто новая строка.
        if (distinctKeys(bl) && distinctKeys(tl) && distinctKeys(ml.filter((x) => !isDict(x) || keyOf(x) !== null))) {
          return mergeLists(bl, ml, tl, path);
        }
      }
    }
    if (decided[path]) return decided[path] === 'mine' ? m : t;
    conflicts.push({ path, mine: m, theirs: t });
    return m;
  };

  const mergeDicts = (b: Dict, m: Dict, t: Dict, path: string): Dict => {
    const out: Dict = {};
    for (const key of new Set([...Object.keys(m), ...Object.keys(t)])) {
      const value = merge(b[key], m[key], t[key], path ? `${path}.${key}` : key, key);
      if (value !== undefined) out[key] = value;
    }
    return out;
  };

  const mergeLists = (b: unknown[], m: unknown[], t: unknown[], path: string): unknown[] => {
    const index = (list: unknown[]) => new Map(list.map((x) => [keyOf(x), x]));
    const [was, now, ours] = [index(b), index(t), index(m)];
    const label = (x: unknown) => `${path}[${String((isDict(x) && x.name) || keyOf(x))}]`;
    const kept = m.map((x) => {
      const key = keyOf(x);
      return key === null ? x : merge(was.get(key), x, now.get(key), label(x), '');
    });
    const rest = t.filter((x) => !ours.has(keyOf(x)))
      .map((x) => merge(was.get(keyOf(x)), undefined, x, label(x), ''));
    return [...kept, ...rest].filter((x) => x !== undefined);
  };

  return { merged: merge(base, mine, theirs, '', '') as T, conflicts };
}

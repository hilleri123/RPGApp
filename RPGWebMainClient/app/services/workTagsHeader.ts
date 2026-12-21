/**
 * Заголовок рабочих тегов для всех запросов к API.
 * Отдельный модуль без зависимостей: его читает base.ts, а пишет хранилище workTags.
 * Сервер ставит эти теги на всё новое в этом сценарии (RPGdata/app/services/work_tags.py).
 */
let current: string | null = null;

export function setWorkTagsHeader(scenarioId: string | null, tags: string[]): void {
  current = scenarioId && tags.length
    ? `${scenarioId} ${tags.map(encodeURIComponent).join(',')}`
    : null;
}

export function workTagsHeader(): string | null {
  return current;
}

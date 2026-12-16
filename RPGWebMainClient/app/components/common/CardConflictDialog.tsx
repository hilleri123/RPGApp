'use client';

import { useEffect, useState } from 'react';
import {
  AlertDialog, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog';
import { Button } from '@/components/ui/button';
import type { Side } from '@/app/lib/mergeCard';
import { useCardConflictsStore } from '@/app/services/stores/cardConflicts';

const LABELS: Record<string, string> = {
  name: 'Имя', description_for_master: 'Описание для мастера', description_for_players: 'Описание для игроков',
  short_desc: 'Коротко', story: 'История', text: 'Текст', description: 'Описание', tags: 'Теги',
  icon_url: 'Иконка', img_url: 'Картинка', map_url: 'Карта', excalidraw_map_json: 'Рисунок карты',
  map_objects: 'Метки на карте', scene_exposures: 'Заготовки сцен', sublocations: 'Вложенные места',
  parent_location_id: 'Внутри локации', owned_items: 'Вещи', contained_items: 'Содержимое',
  value: 'Значение', min_value: 'Минимум', max_value: 'Максимум', character_id: 'Персонаж', qty: 'Количество',
  hp: 'Здоровье', max_hp: 'Максимум здоровья', armor: 'Броня', level: 'Уровень', xp: 'Опыт', wallet: 'Кошелёк',
};

const label = (path: string) =>
  path.replace(/^data\./, '').split('.')
    .map((part) => part.replace(/^[^[]+/, (name) => LABELS[name] ?? name).replace(/\[(.*)\]$/, ' «$1»'))
    .join(' → ');

function show(value: unknown): string {
  if (value === null || value === undefined || value === '') return 'пусто';
  if (typeof value === 'boolean') return value ? 'да' : 'нет';
  if (typeof value === 'string') return value.replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim() || 'пусто';
  if (Array.isArray(value) && value.every((x) => typeof x !== 'object')) return value.join(', ') || 'пусто';
  if (typeof value === 'object') {
    const name = (value as { name?: unknown }).name;
    return typeof name === 'string' && name ? name : JSON.stringify(value);
  }
  return String(value);
}

const SIDES: { side: Side; title: string }[] = [
  { side: 'mine', title: 'Моя правка' },
  { side: 'theirs', title: 'Сейчас в игре' },
];

/** Одно и то же поле изменили и мастер, и игра: спрашиваем, что оставить. */
export function CardConflictDialog() {
  const question = useCardConflictsStore((s) => s.question);
  const [choice, setChoice] = useState<Record<string, Side>>({});

  useEffect(() => {
    setChoice(Object.fromEntries((question?.conflicts ?? []).map((c) => [c.path, 'mine' as Side])));
  }, [question]);

  if (!question) return null;
  return (
    <AlertDialog open onOpenChange={(open) => { if (!open) question.answer(null); }}>
      <AlertDialogContent className="max-h-[85vh] max-w-2xl overflow-y-auto">
        <AlertDialogHeader>
          <AlertDialogTitle>Пока вы правили, это изменилось в игре</AlertDialogTitle>
          <AlertDialogDescription>
            Остальные ваши правки сохранятся, другие изменения из игры останутся. Здесь нужно выбрать.
          </AlertDialogDescription>
        </AlertDialogHeader>
        <div className="space-y-4">
          {question.conflicts.map((c) => (
            <fieldset key={c.path}>
              <legend className="mb-1 text-sm font-medium">{label(c.path)}</legend>
              <div className="grid gap-2 sm:grid-cols-2">
                {SIDES.map(({ side, title }) => (
                  <label key={side} className={`flex cursor-pointer gap-2 rounded border p-2 text-sm ${
                    choice[c.path] === side ? 'border-primary bg-primary/10' : 'border-border'}`}>
                    <input type="radio" name={c.path} className="mt-1" checked={choice[c.path] === side}
                      onChange={() => setChoice((p) => ({ ...p, [c.path]: side }))} />
                    <span className="min-w-0">
                      <span className="block text-xs text-muted-foreground">{title}</span>
                      <span className="block max-h-40 overflow-y-auto break-words">{show(c[side])}</span>
                    </span>
                  </label>
                ))}
              </div>
            </fieldset>
          ))}
        </div>
        <AlertDialogFooter>
          <Button variant="ghost" onClick={() => question.answer(null)}>Вернуться к правке</Button>
          <Button onClick={() => question.answer(choice)}>Сохранить</Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}

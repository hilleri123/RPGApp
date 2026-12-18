'use client';

import { TRAUMA_OPTIONS } from '../../../i18n';
import { ResistResult, RollResult, Stage, Traumas, contextOf, type StageProps } from '../ui';

export function WrapUpStage({ action, value, patch }: StageProps) {
  const broken: any[] = contextOf(action).traumas ?? [];
  return (
    <Stage title="Итог" action={action}>
      <RollResult action={action} />
      <ResistResult action={action} />
      {broken.map((b) => (
        <label key={b.character_id} className="text-sm text-muted-foreground">
          Стресс заполнен: травма для персонажа «{b.character_name}»
          <select
            className="w-full border border-gray-600 rounded px-2 py-1 text-sm text-white bg-gray-800"
            value={value?.traumas?.[b.character_id] ?? ''}
            onChange={(e) => patch({ traumas: { ...value?.traumas, [b.character_id]: e.target.value } })}
          >
            <option value="">Выберите травму</option>
            {TRAUMA_OPTIONS.filter((t) => !(b.had ?? []).includes(t.value)).map((t) => (
              <option key={t.value} value={t.value}>{t.label}</option>
            ))}
          </select>
        </label>
      ))}
      <textarea
        className="border rounded px-2 py-1 bg-background text-sm"
        placeholder="Что получилось (необязательно)"
        rows={3}
        value={value?.summary ?? ''}
        onChange={(e) => patch({ summary: e.target.value })}
      />
    </Stage>
  );
}

export function CompletedStage({ action, waiting }: { action: any; waiting?: boolean }) {
  const ctx = contextOf(action);
  return (
    <Stage title={waiting ? 'Мастер подводит итог' : 'Завершено'} action={action}>
      <RollResult action={action} />
      <ResistResult action={action} />
      {waiting ? null : <Traumas list={ctx.traumas ?? []} />}
      {ctx.summary ? <div className="text-sm whitespace-pre-wrap">{ctx.summary}</div> : null}
    </Stage>
  );
}

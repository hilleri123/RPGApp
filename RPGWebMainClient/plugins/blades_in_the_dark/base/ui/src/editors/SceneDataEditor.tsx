'use client';

const MODES = [
  { id: 'travel', title: 'Дело', hint: 'Персонажи бросают на действия.' },
  { id: 'rest', title: 'Передышка', hint: 'Хода «Действие» в сцене нет.' },
];

export const modeTitle = (mode: unknown) => (MODES.find((m) => m.id === mode) ?? MODES[0]).title;

export default function SceneDataEditor({ data, onChange }: { data: Record<string, any>; onChange: (next: Record<string, any>) => void }) {
  const mode = data?.mode ?? 'travel';
  return (
    <div className="flex gap-2">
      {MODES.map((m) => (
        <button
          key={m.id}
          type="button"
          aria-pressed={mode === m.id}
          onClick={() => onChange({ ...(data ?? {}), mode: m.id })}
          className={`flex-1 rounded border px-3 py-2 text-left ${mode === m.id ? 'border-sky-400 bg-sky-500/10' : 'border-zinc-600'}`}
        >
          <div className="text-sm font-semibold text-white">{m.title}</div>
          <div className="text-xs text-white/60">{m.hint}</div>
        </button>
      ))}
    </div>
  );
}

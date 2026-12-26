'use client';

import { useEffect, useRef, useState } from 'react';
import { ImagePlus, X } from 'lucide-react';

/** Готовые цвета сценария: различимы на тёмном фоне и между собой. */
export const SCENARIO_COLORS = [
  '#ef4444',
  '#f97316',
  '#eab308',
  '#22c55e',
  '#14b8a6',
  '#3b82f6',
  '#8b5cf6',
  '#ec4899',
  '#a16207',
  '#64748b',
];

const SIZES = {
  sm: 'h-8 w-8 text-sm rounded-md',
  md: 'h-10 w-10 text-base rounded-lg',
  lg: 'h-16 w-16 text-2xl rounded-xl',
} as const;

/** Значок сценария: его картинка или первая буква названия, в рамке его цвета. */
export function ScenarioMark({
  name,
  iconUrl,
  color,
  size = 'md',
  className = '',
}: {
  name?: string | null;
  iconUrl?: string | null;
  color?: string | null;
  size?: keyof typeof SIZES;
  className?: string;
}) {
  const [broken, setBroken] = useState(false);
  useEffect(() => setBroken(false), [iconUrl]);
  const letter = (name ?? '').trim().charAt(0).toUpperCase() || '?';
  const tint = color ?? '#6b7280';
  return (
    <span
      className={`inline-flex shrink-0 items-center justify-center overflow-hidden border-2 font-semibold ${SIZES[size]} ${className}`}
      style={{ borderColor: tint, backgroundColor: `${tint}33`, color: '#f3f4f6' }}
      aria-hidden
    >
      {iconUrl && !broken ? (
        <img src={iconUrl} alt="" className="h-full w-full object-cover" onError={() => setBroken(true)} />
      ) : (
        letter
      )}
    </span>
  );
}

/** Полоска цвета сценария слева у строки списка. */
export function scenarioStripe(color?: string | null): React.CSSProperties | undefined {
  return color ? { boxShadow: `inset 4px 0 0 ${color}` } : undefined;
}

/** Картинка и цвет сценария в окне правки. */
export function ScenarioLookFields({
  name,
  iconUrl,
  color,
  file,
  onFile,
  onColor,
}: {
  name: string;
  iconUrl?: string | null;
  color: string | null;
  file: File | null;
  onFile: (file: File | null) => void;
  onColor: (color: string | null) => void;
}) {
  const input = useRef<HTMLInputElement>(null);
  const [preview, setPreview] = useState<string | null>(null);
  useEffect(() => {
    if (!file) {
      setPreview(null);
      return;
    }
    const url = URL.createObjectURL(file);
    setPreview(url);
    return () => URL.revokeObjectURL(url);
  }, [file]);

  return (
    <div className="flex items-start gap-4">
      <button
        type="button"
        onClick={() => input.current?.click()}
        className="group relative"
        title="Загрузить картинку сценария"
      >
        <ScenarioMark name={name} iconUrl={preview ?? iconUrl} color={color} size="lg" />
        <span className="absolute inset-0 flex items-center justify-center rounded-xl bg-black/50 opacity-0 transition group-hover:opacity-100">
          <ImagePlus className="h-5 w-5 text-white" />
        </span>
      </button>
      <input
        ref={input}
        type="file"
        accept="image/*"
        className="hidden"
        onChange={(e) => {
          onFile(e.target.files?.[0] ?? null);
          e.target.value = '';
        }}
      />
      <div className="min-w-0 flex-1 space-y-2">
        <div className="text-sm text-gray-300">Картинка и цвет — чтобы сценарий было легко узнать в списках</div>
        <div className="flex flex-wrap items-center gap-1.5">
          {SCENARIO_COLORS.map((c) => (
            <button
              key={c}
              type="button"
              onClick={() => onColor(c)}
              title={c}
              className={`h-6 w-6 rounded-full border-2 transition ${
                color === c ? 'scale-110 border-white' : 'border-transparent hover:border-white/50'
              }`}
              style={{ backgroundColor: c }}
            />
          ))}
          <label
            className="relative h-6 w-6 cursor-pointer overflow-hidden rounded-full border-2 border-dashed border-white/40"
            title="Свой цвет"
            style={color && !SCENARIO_COLORS.includes(color) ? { backgroundColor: color, borderStyle: 'solid' } : undefined}
          >
            <input
              type="color"
              value={color ?? '#6b7280'}
              onChange={(e) => onColor(e.target.value)}
              className="absolute inset-0 cursor-pointer opacity-0"
            />
          </label>
          {color ? (
            <button
              type="button"
              onClick={() => onColor(null)}
              className="ml-1 inline-flex items-center gap-1 text-xs text-gray-400 hover:text-gray-200"
            >
              <X className="h-3 w-3" /> без цвета
            </button>
          ) : null}
        </div>
        {file ? (
          <button
            type="button"
            onClick={() => onFile(null)}
            className="inline-flex items-center gap-1 text-xs text-gray-400 hover:text-gray-200"
          >
            <X className="h-3 w-3" /> не менять картинку ({file.name})
          </button>
        ) : null}
      </div>
    </div>
  );
}

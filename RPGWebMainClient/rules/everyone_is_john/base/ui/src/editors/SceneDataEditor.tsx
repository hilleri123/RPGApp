'use client';

import { useEffect, useMemo, useRef } from 'react';
import { Input } from '@/components/ui/input';

import type { ValidationIssue, SceneConfig, SceneData } from '../types';

type Props = {
  data: Record<string, any>;
  scene?: { characters?: Array<{ id: string; name: string }> };
  config?: SceneConfig;
  issues?: ValidationIssue[];
  onChange: (next: Record<string, any>) => void;
};

function normalizeIssuePath(p: string) {
  return p.startsWith('data.') ? p.slice(5) : p;
}

function isPlainObject(x: any): x is Record<string, any> {
  return !!x && typeof x === 'object' && !Array.isArray(x);
}

function isEmptyData(x: any) {
  if (!isPlainObject(x)) return true;
  return Object.keys(x).length === 0;
}

function asInt(x: any, fb = 0) {
  const n = Number(x);
  if (!Number.isFinite(n)) return fb;
  return Math.trunc(n);
}

function clampInt(n: number, min?: number, max?: number) {
  let v = Math.trunc(n);
  if (typeof min === 'number') v = Math.max(min, v);
  if (typeof max === 'number') v = Math.min(max, v);
  return v;
}

export default function SceneDataEditor({ data, scene, config, issues, onChange }: Props) {
  const initKeyRef = useRef<string | null>(null);

  // init from config.initialData if editor is empty
  useEffect(() => {
    const init = config?.initialData;
    if (!init) return;

    const key = String((config as any)?.id ?? (config as any)?.schemaId ?? 'default');
    if (initKeyRef.current === key) return;

    if (!isEmptyData(data)) {
      initKeyRef.current = key;
      return;
    }

    initKeyRef.current = key;
    onChange(structuredClone(init) as any);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [config, onChange]);

  // normalize incoming data shape
  useEffect(() => {
    const init = (config?.initialData ?? { buff: 0, character_id: null }) as SceneData;

    if (!isPlainObject(data)) {
      onChange(structuredClone(init) as any);
      return;
    }

    const next: any = structuredClone(data);
    let changed = false;

    // character_id: '' -> null, trim string
    if (next.character_id == null || next.character_id === '') {
      if (next.character_id !== null) {
        next.character_id = null;
        changed = true;
      }
    } else {
      const s = String(next.character_id).trim();
      if (s !== next.character_id) {
        next.character_id = s;
        changed = true;
      }
    }

    // buff: int + clamp
    const min = config?.constraints?.buffMin;
    const max = config?.constraints?.buffMax;

    const buffInt = clampInt(asInt(next.buff, init.buff ?? 0), min, max);
    if (buffInt !== next.buff) {
      next.buff = buffInt;
      changed = true;
    }

    if (changed) onChange(next);
  }, [config?.constraints?.buffMin, config?.constraints?.buffMax, config?.initialData, data, onChange]);

  const value = (isPlainObject(data) ? data : {}) as SceneData;

  const issueMap = useMemo(() => {
    const m = new Map<string, ValidationIssue>();
    for (const i of issues ?? []) m.set(normalizeIssuePath(i.path), i);
    return m;
  }, [issues]);

  const err = (path: string) => issueMap.get(path)?.message;

  const min = config?.constraints?.buffMin;
  const max = config?.constraints?.buffMax;

  const setPatch = (patch: Partial<SceneData>) => {
    onChange({ ...(structuredClone(value) as any), ...(patch as any) });
  };

  return (
    <div className="space-y-4">
      <label className="block space-y-1">
        <div className="text-sm text-white/80">Джоном управляет</div>
        <select
          className="w-full rounded border border-gray-600 bg-gray-800 px-3 py-2 text-sm text-white"
          value={value.character_id ?? ''}
          onChange={(e) => setPatch({ character_id: e.target.value || null })}
        >
          <option value="">Никто: нужна инициатива</option>
          {value.character_id && !scene?.characters?.some((c) => c.id === value.character_id) ? (
            <option value={value.character_id}>Персонаж не из этой сцены</option>
          ) : null}
          {(scene?.characters ?? []).map((c) => <option key={c.id} value={c.id}>{c.name}</option>)}
        </select>
        {err('character_id') ? <div className="text-xs text-red-400">{err('character_id')}</div> : null}
      </label>

      {/* buff */}
      <div className="space-y-1">
        <div className="text-sm text-white/80">Перевес ставки</div>
        <Input
          type="number"
          value={String(value.buff ?? 0)}
          onChange={(e) => {
            const n = clampInt(asInt(e.target.value, 0), min, max);
            setPatch({ buff: n });
          }}
          className={err('buff') ? 'border-red-500 focus-visible:ring-red-500/30' : undefined}
        />
        {(typeof min === 'number' || typeof max === 'number') ? (
          <div className="text-xs text-white/50">
            {typeof min === 'number' ? `мин: ${min}` : null}
            {typeof min === 'number' && typeof max === 'number' ? ' · ' : null}
            {typeof max === 'number' ? `макс: ${max}` : null}
          </div>
        ) : null}
        {err('buff') ? <div className="text-xs text-red-400">{err('buff')}</div> : null}
      </div>
    </div>
  );
}

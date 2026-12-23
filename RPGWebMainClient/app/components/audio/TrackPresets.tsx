'use client';

import React, { useEffect, useRef, useState } from 'react';
import { Check, Pencil, Play, Plus, Repeat, Square, Trash2, X } from 'lucide-react';
import { Input } from '@/components/ui/input';
import { Button } from '@/components/ui/button';
import { audioApiService } from '@/app/services/api/audio';
import type { AudioPreset, AudioTrack } from '@/app/services/types/audio';
import { cutOf, fmtTime, parseTime, watchCut } from './cutPlayback';

type Draft = { name: string; start: string; end: string; loop: boolean; volume: number };

const emptyDraft: Draft = { name: '', start: '0:00', end: '', loop: true, volume: 1 };

function draftOf(p: AudioPreset): Draft {
  return { name: p.name, start: fmtTime(p.start_sec), end: fmtTime(p.end_sec), loop: p.loop, volume: p.volume };
}

/** Заготовки трека: кусок от и до, по кругу или один раз, своя громкость. */
export function TrackPresets({ track, onChange }: { track: AudioTrack; onChange: (presets: AudioPreset[]) => void }) {
  const presets = track.presets ?? [];
  const audioRef = useRef<HTMLAudioElement | null>(null);
  const unwatch = useRef<(() => void) | null>(null);
  const [previewing, setPreviewing] = useState<string | null>(null);
  const [editing, setEditing] = useState<string | 'new' | null>(null);
  const [draft, setDraft] = useState<Draft>(emptyDraft);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => () => unwatch.current?.(), []);

  const stopPreview = () => {
    unwatch.current?.();
    unwatch.current = null;
    audioRef.current?.pause();
    setPreviewing(null);
  };

  const preview = (key: string, cut: { start_sec: number; end_sec: number | null; loop: boolean; volume: number }) => {
    const el = audioRef.current;
    if (!el) return;
    if (previewing === key) {
      stopPreview();
      return;
    }
    unwatch.current?.();
    el.volume = Math.min(1, Math.max(0, cut.volume));
    el.currentTime = cut.start_sec;
    unwatch.current = watchCut(el, cutOf(cut), () => setPreviewing(null));
    el.play().catch(() => {});
    setPreviewing(key);
  };

  const here = () => fmtTime(audioRef.current?.currentTime ?? 0);

  const parsed = () => {
    const start = parseTime(draft.start) ?? (draft.start.trim() === '' ? 0 : null);
    const end = draft.end.trim() === '' ? null : parseTime(draft.end);
    if (!draft.name.trim()) return { problem: 'Назови заготовку' };
    if (start == null) return { problem: 'Начало: минуты:секунды, например 1:23.5' };
    if (draft.end.trim() !== '' && end == null) return { problem: 'Конец: минуты:секунды или пусто — до конца трека' };
    if (end != null && end <= start) return { problem: 'Конец должен быть позже начала' };
    return { body: { name: draft.name.trim(), start_sec: start, end_sec: end, loop: draft.loop, volume: draft.volume } };
  };

  const save = async () => {
    const { problem, body } = parsed();
    if (problem || !body) {
      setError(problem ?? null);
      return;
    }
    setSaving(true);
    setError(null);
    try {
      if (editing === 'new') {
        const created = await audioApiService.createPreset(track.id, body);
        onChange([...presets, created]);
      } else if (editing) {
        const updated = await audioApiService.updatePreset(editing, body);
        onChange(presets.map((p) => (p.id === updated.id ? updated : p)));
      }
      setEditing(null);
    } catch (e: any) {
      setError(e?.message || 'Не сохранилось');
    } finally {
      setSaving(false);
    }
  };

  const remove = async (p: AudioPreset) => {
    if (!window.confirm(`Удалить заготовку «${p.name}»? Экспозиции с ней будут играть трек целиком.`)) return;
    try {
      await audioApiService.deletePreset(p.id);
      onChange(presets.filter((x) => x.id !== p.id));
    } catch (e: any) {
      setError(e?.message || 'Не удалилось');
    }
  };

  const draftCut = () => {
    const { body } = parsed();
    return body ? { start_sec: body.start_sec, end_sec: body.end_sec, loop: body.loop, volume: body.volume } : null;
  };

  return (
    <div className="space-y-3 rounded-md border border-gray-700 bg-gray-900/60 p-3">
      <audio ref={audioRef} controls preload="metadata" src={track.url} className="w-full" onPause={() => {
        if (previewing) setPreviewing(null);
      }} />

      {presets.length === 0 && editing !== 'new' && (
        <div className="text-xs text-gray-500">Заготовок нет: в экспозиции трек играет целиком.</div>
      )}

      {presets.map((p) =>
        editing === p.id ? null : (
          <div key={p.id} className="flex items-center gap-2 rounded border border-gray-700 bg-gray-800/60 px-3 py-2 text-sm">
            <button
              type="button"
              onClick={() => preview(p.id, p)}
              className="rounded p-1 text-gray-300 hover:bg-indigo-500/20 hover:text-indigo-300"
              aria-label={previewing === p.id ? 'Остановить' : 'Прослушать'}
            >
              {previewing === p.id ? <Square className="w-3.5 h-3.5" /> : <Play className="w-3.5 h-3.5" />}
            </button>
            <span className="font-medium text-gray-100">{p.name}</span>
            <span className="text-xs text-gray-400 tabular-nums">
              {fmtTime(p.start_sec)} — {p.end_sec != null ? fmtTime(p.end_sec) : 'конец'}
            </span>
            {p.loop && <Repeat className="w-3.5 h-3.5 text-gray-400" aria-label="по кругу" />}
            <span className="text-xs text-gray-500">{Math.round(p.volume * 100)}%</span>
            <div className="ml-auto flex gap-1">
              <button type="button" onClick={() => { setEditing(p.id); setDraft(draftOf(p)); setError(null); }}
                className="rounded p-1 text-gray-400 hover:text-gray-200" aria-label="Изменить заготовку">
                <Pencil className="w-3.5 h-3.5" />
              </button>
              <button type="button" onClick={() => remove(p)}
                className="rounded p-1 text-gray-400 hover:bg-red-500/15 hover:text-red-400" aria-label="Удалить заготовку">
                <Trash2 className="w-3.5 h-3.5" />
              </button>
            </div>
          </div>
        ),
      )}

      {editing ? (
        <div className="space-y-2 rounded border border-indigo-500/40 bg-gray-800/60 p-3 text-sm">
          <Input value={draft.name} onChange={(e) => setDraft({ ...draft, name: e.target.value })}
            placeholder="Название, например: Припев" />
          <div className="grid grid-cols-2 gap-2">
            <label className="space-y-1">
              <span className="text-xs text-gray-400">С</span>
              <div className="flex gap-1">
                <Input value={draft.start} onChange={(e) => setDraft({ ...draft, start: e.target.value })} placeholder="0:00" />
                <Button type="button" size="sm" variant="outline" onClick={() => setDraft({ ...draft, start: here() })}
                  title="Взять место из плеера выше">отсюда</Button>
              </div>
            </label>
            <label className="space-y-1">
              <span className="text-xs text-gray-400">По (пусто — до конца)</span>
              <div className="flex gap-1">
                <Input value={draft.end} onChange={(e) => setDraft({ ...draft, end: e.target.value })} placeholder="конец" />
                <Button type="button" size="sm" variant="outline" onClick={() => setDraft({ ...draft, end: here() })}
                  title="Взять место из плеера выше">досюда</Button>
              </div>
            </label>
          </div>
          <div className="flex flex-wrap items-center gap-4">
            <label className="flex items-center gap-2 text-gray-300">
              <input type="checkbox" checked={draft.loop} onChange={(e) => setDraft({ ...draft, loop: e.target.checked })} />
              По кругу
            </label>
            <label className="flex flex-1 items-center gap-2 text-xs text-gray-400">
              Громкость
              <input type="range" min={0} max={1} step={0.05} value={draft.volume} className="flex-1 accent-indigo-500"
                onChange={(e) => setDraft({ ...draft, volume: Number(e.target.value) })} />
              <span className="w-8 text-right tabular-nums">{Math.round(draft.volume * 100)}%</span>
            </label>
          </div>
          {error && <div className="text-xs text-red-300">{error}</div>}
          <div className="flex gap-2">
            <Button type="button" size="sm" variant="secondary" disabled={saving} onClick={save}>
              <Check className="w-3.5 h-3.5 mr-1" /> Сохранить
            </Button>
            <Button type="button" size="sm" variant="outline" onClick={() => {
              const cut = draftCut();
              if (cut) preview('draft', cut);
              else setError(parsed().problem ?? null);
            }}>
              {previewing === 'draft' ? <Square className="w-3.5 h-3.5 mr-1" /> : <Play className="w-3.5 h-3.5 mr-1" />}
              Прослушать
            </Button>
            <Button type="button" size="sm" variant="outline" onClick={() => { setEditing(null); setError(null); stopPreview(); }}>
              <X className="w-3.5 h-3.5 mr-1" /> Отмена
            </Button>
          </div>
        </div>
      ) : (
        <Button type="button" size="sm" variant="outline" onClick={() => { setEditing('new'); setDraft(emptyDraft); setError(null); }}>
          <Plus className="w-3.5 h-3.5 mr-1" /> Заготовка
        </Button>
      )}
      {error && !editing && <div className="text-xs text-red-300">{error}</div>}
    </div>
  );
}

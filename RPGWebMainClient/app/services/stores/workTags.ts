import { useEffect } from 'react';
import { create } from 'zustand';
import { setWorkTagsHeader } from '@/app/services/workTagsHeader';

/**
 * Рабочие теги мастера: над чем он сейчас работает в сценарии («Швейцария», фронт…).
 * Списки всех вкладок показывают только объекты с этими тегами, а новые объекты
 * получают их сами. Выбор помнит браузер, у каждого сценария свой.
 */
const STORAGE_KEY = 'scenario.workTags';

function readAll(): Record<string, string[]> {
  if (typeof window === 'undefined') return {};
  try {
    const raw = JSON.parse(window.localStorage.getItem(STORAGE_KEY) || '{}');
    return raw && typeof raw === 'object' ? raw : {};
  } catch {
    return {};
  }
}

type WorkTagsState = {
  byScenario: Record<string, string[]>;
  /** Сценарий открыт в редакторе: только тогда теги уходят в запросы. */
  activeScenarioId: string | null;
  setTags: (scenarioId: string, tags: string[]) => void;
  activate: (scenarioId: string | null) => void;
};

export const useWorkTagsStore = create<WorkTagsState>((set, get) => ({
  byScenario: readAll(),
  activeScenarioId: null,
  setTags: (scenarioId, tags) => {
    const byScenario = { ...get().byScenario };
    if (tags.length) byScenario[scenarioId] = tags;
    else delete byScenario[scenarioId];
    set({ byScenario });
    try {
      window.localStorage.setItem(STORAGE_KEY, JSON.stringify(byScenario));
    } catch {
      // Без localStorage выбор просто не переживёт перезагрузку.
    }
    if (get().activeScenarioId === scenarioId) setWorkTagsHeader(scenarioId, tags);
  },
  activate: (scenarioId) => {
    set({ activeScenarioId: scenarioId });
    setWorkTagsHeader(scenarioId, scenarioId ? get().byScenario[scenarioId] ?? [] : []);
  },
}));

const EMPTY: string[] = [];

/** Рабочие теги сценария (пусто вне редактора сценария). */
export function useWorkTags(scenarioId: string | null | undefined): string[] {
  return useWorkTagsStore((s) => (scenarioId ? s.byScenario[scenarioId] ?? EMPTY : EMPTY));
}

/** Редактор сценария открыт: его рабочие теги уходят в запросы, пока он на экране. */
export function useActivateWorkTags(scenarioId: string | null | undefined): void {
  const activate = useWorkTagsStore((s) => s.activate);
  useEffect(() => {
    if (!scenarioId) return;
    activate(String(scenarioId));
    return () => activate(null);
  }, [scenarioId, activate]);
}

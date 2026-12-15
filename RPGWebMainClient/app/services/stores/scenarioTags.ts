import { useEffect } from 'react';
import { create } from 'zustand';
import { ScenarioScopedApiService } from '@/app/services/api/scenario_scoped';
import type { ScenarioTag } from '@/app/services/types2';

/**
 * Теги открытого сценария: подписи для чипов и теги текущей игры.
 * На экране всегда один сценарий, поэтому хранилище одно на вкладку.
 */
type ScenarioTagsState = {
  scenarioId: string | null;
  pool: ScenarioTag[];
  gameTags: string[];
  load: (scenarioId: string) => Promise<void>;
  setGameTags: (tags: string[]) => void;
};

export const useScenarioTagsStore = create<ScenarioTagsState>((set, get) => ({
  scenarioId: null,
  pool: [],
  gameTags: [],
  load: async (scenarioId) => {
    if (get().scenarioId !== scenarioId) set({ scenarioId, pool: [], gameTags: [] });
    try {
      const pool = await new ScenarioScopedApiService(scenarioId).getScenarioTags();
      if (get().scenarioId === scenarioId) set({ pool });
    } catch {
      // Без подписей чипы покажут ключи тегов.
    }
  },
  setGameTags: (gameTags) => set({ gameTags }),
}));

/** Подгружает теги сценария. `gameTags` передаёт только стол: это теги идущей игры. */
export function useLoadScenarioTags(scenarioId: string | null | undefined, gameTags?: string[]) {
  const load = useScenarioTagsStore((s) => s.load);
  const setGameTags = useScenarioTagsStore((s) => s.setGameTags);
  const key = gameTags?.join('\n');
  useEffect(() => {
    if (scenarioId) void load(String(scenarioId));
  }, [scenarioId, load]);
  useEffect(() => {
    if (scenarioId && key !== undefined) setGameTags(key ? key.split('\n') : []);
  }, [scenarioId, key, setGameTags]);
}

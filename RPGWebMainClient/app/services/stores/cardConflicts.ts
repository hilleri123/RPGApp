import { create } from 'zustand';
import type { CardConflict, Side } from '@/app/lib/mergeCard';

type Question = { conflicts: CardConflict[]; answer: (choice: Record<string, Side> | null) => void };

export const useCardConflictsStore = create<{ question: Question | null }>(() => ({ question: null }));

/** Спросить мастера, чьи значения оставить. null — не сохранять. */
export function askAboutConflicts(conflicts: CardConflict[]): Promise<Record<string, Side> | null> {
  useCardConflictsStore.getState().question?.answer(null);
  return new Promise((resolve) => {
    const answer = (choice: Record<string, Side> | null) => {
      useCardConflictsStore.setState({ question: null });
      resolve(choice);
    };
    useCardConflictsStore.setState({ question: { conflicts, answer } });
  });
}

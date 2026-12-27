'use client';

import { TableThemeProvider } from '@/app/components/theme/TableThemeProvider';
import type { ThemeScope } from '@/app/lib/themes/choice';
import { useScenario } from './ScenarioContext';

/** Личного выбора в редакторе нет: мастер видит ту тему, что стоит у сценария. */
const NO_CHOICE: ThemeScope = [];

export function ScenarioTheme({ children }: { children: React.ReactNode }) {
  const { scenario } = useScenario();
  return <TableThemeProvider scenarioTheme={scenario?.theme ?? null} scope={NO_CHOICE}>{children}</TableThemeProvider>;
}

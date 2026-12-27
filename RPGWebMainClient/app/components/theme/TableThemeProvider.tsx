'use client';

import { createContext, useCallback, useContext, useLayoutEffect, useMemo, useState } from 'react';
import { setEntityLook } from '@/lib/constants';
import { DEFAULT_THEME, findTheme, themeVars } from '@/app/lib/themes';
import { readChoice, writeChoice, type ThemeScope } from '@/app/lib/themes/choice';

interface TableThemeValue {
  /** Тема сценария. */
  scenarioTheme: string | null;
  /** Личный выбор; null — как у сценария. */
  choice: string | null;
  choose: (theme: string | null) => void;
}

const Context = createContext<TableThemeValue | null>(null);

export function useTableTheme(): TableThemeValue | null {
  return useContext(Context);
}

/**
 * Одевает экраны внутри себя в тему сценария или в ту, что человек выбрал сам. Переменные ставятся на
 * <html>: окна и всплывающие списки рисуются вне дерева экрана. Ушли с экрана — всё как было.
 */
export function TableThemeProvider({
  scenarioTheme = null,
  scope,
  children,
}: {
  scenarioTheme?: string | null;
  scope: ThemeScope;
  children: React.ReactNode;
}) {
  const scopeKey = scope.filter(Boolean).join('|');
  const [picked, setPicked] = useState<{ key: string; theme: string | null }>({ key: '', theme: null });
  const choice = useMemo(
    () => (picked.key === scopeKey ? picked.theme : readChoice(scopeKey.split('|'))),
    [picked, scopeKey],
  );

  const choose = useCallback((theme: string | null) => {
    writeChoice(scopeKey.split('|'), theme);
    setPicked({ key: scopeKey, theme });
  }, [scopeKey]);

  const theme = findTheme(choice ?? scenarioTheme);

  // Значки и цвета объектов читаются при отрисовке, поэтому тему нужно назвать до детей.
  setEntityLook(theme);

  useLayoutEffect(() => {
    if (!theme) return;
    const root = document.documentElement;
    const vars = themeVars(theme);
    root.dataset.tableTheme = theme.id;
    for (const [name, value] of Object.entries(vars)) root.style.setProperty(name, value);
    return () => {
      delete root.dataset.tableTheme;
      for (const name of Object.keys(vars)) root.style.removeProperty(name);
    };
  }, [theme]);

  useLayoutEffect(() => {
    setEntityLook(theme);
    return () => setEntityLook(null);
  }, [theme]);

  const value = useMemo(() => ({ scenarioTheme, choice, choose }), [scenarioTheme, choice, choose]);
  // key: запомненные части экрана перерисовываются с новыми значками объектов.
  return <Context.Provider value={value}><Themed key={theme?.id ?? DEFAULT_THEME}>{children}</Themed></Context.Provider>;
}

function Themed({ children }: { children: React.ReactNode }) {
  return <>{children}</>;
}

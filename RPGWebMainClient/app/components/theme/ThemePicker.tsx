'use client';

import { useState } from 'react';
import { Check, Palette } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { DEFAULT_THEME, findTheme, THEMES, themeVars, type TableTheme } from '@/app/lib/themes';
import { useTableTheme } from './TableThemeProvider';

/** Образец темы: её фон, угол и цвета объектов. Переменные темы действуют только внутри образца. */
function Sample({ theme }: { theme: TableTheme | null }) {
  const colors = theme
    ? [theme.colors.character, theme.colors.npc, theme.colors.enemy_npc, theme.colors.item]
    : ['#388ff7', '#42d17e', '#f44436', '#a259ff'];
  return (
    <span
      className="relative block h-16 w-full overflow-hidden rounded-md border border-gray-700"
      style={{
        ...(theme ? themeVars(theme) : {}),
        backgroundColor: 'rgb(var(--tw-gray-900, 17 24 39))',
        ...(theme
          ? {
              backgroundImage: 'var(--theme-corner-tl), var(--theme-corner-br)',
              backgroundPosition: 'left top, right bottom',
              backgroundRepeat: 'no-repeat',
              backgroundSize: '44px',
            }
          : {}),
      } as React.CSSProperties}
      aria-hidden
    >
      <span className="absolute inset-0 flex items-center justify-center gap-1.5">
        {colors.map((c) => (
          <span key={c} className="h-3.5 w-3.5 rounded-sm" style={{ backgroundColor: c }} />
        ))}
      </span>
    </span>
  );
}

function Tile({ theme, name, hint, active, onPick }: {
  theme: TableTheme | null;
  name: string;
  hint: string;
  active: boolean;
  onPick: () => void;
}) {
  return (
    <button
      type="button"
      onClick={onPick}
      aria-pressed={active}
      className={`rounded-lg border-2 p-1.5 text-left transition ${
        active ? 'border-blue-500 bg-gray-700/50' : 'border-transparent hover:border-gray-600'
      }`}
    >
      <Sample theme={theme} />
      <span className="mt-1.5 flex items-center gap-1 text-sm font-medium text-white">
        {name}
        {active ? <Check className="h-3.5 w-3.5 text-blue-400" /> : null}
      </span>
      <span className="block text-xs text-gray-400">{hint}</span>
    </button>
  );
}

/** Плитки тем. `inherit` — первая плитка «как у сценария» с его темой. */
export function ThemeTiles({ value, onChange, inherit }: {
  value: string | null;
  onChange: (theme: string | null) => void;
  inherit?: { theme: string | null };
}) {
  const inherited = findTheme(inherit?.theme);
  const tile = (t: TableTheme) => (
    <Tile key={t.id} theme={t} name={t.name} hint={t.hint} active={value === t.id} onPick={() => onChange(t.id)} />
  );
  return (
    <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
      {inherit ? (
        <Tile
          theme={inherited}
          name="Как у сценария"
          hint={inherited?.name ?? 'Обычная'}
          active={value === null}
          onPick={() => onChange(null)}
        />
      ) : null}
      <Tile
        theme={null}
        name="Обычная"
        hint="Без украшений"
        active={inherit ? value === DEFAULT_THEME : !findTheme(value)}
        onPick={() => onChange(inherit ? DEFAULT_THEME : null)}
      />
      {THEMES.filter((t) => !t.festive).map(tile)}
      <span className="col-span-full mt-2 text-xs font-medium uppercase tracking-wide text-gray-400">Праздники и сезоны</span>
      {THEMES.filter((t) => t.festive).map(tile)}
    </div>
  );
}

/** Кнопка личного выбора темы: лобби и стол. */
export function ThemeButton({ className = '', compact = false }: { className?: string; compact?: boolean }) {
  const table = useTableTheme();
  const [open, setOpen] = useState(false);
  if (!table) return null;
  return (
    <>
      <Button
        type="button"
        variant="outline"
        size={compact ? 'icon' : 'default'}
        className={className}
        onClick={() => setOpen(true)}
        title="Оформление"
        aria-label="Оформление"
      >
        <Palette className="h-4 w-4" />
        {compact ? null : 'Оформление'}
      </Button>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent className="sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>Оформление</DialogTitle>
          </DialogHeader>
          <p className="mb-3 text-sm text-gray-400">
            Меняется только вид и только у вас. В игре останется то, что выберете здесь.
          </p>
          <ThemeTiles
            value={table.choice}
            onChange={(theme) => {
              setOpen(false);
              table.choose(theme);
            }}
            inherit={{ theme: table.scenarioTheme }}
          />
        </DialogContent>
      </Dialog>
    </>
  );
}

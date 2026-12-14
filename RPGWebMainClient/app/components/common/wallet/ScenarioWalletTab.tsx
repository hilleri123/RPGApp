'use client';

import { useCallback, useEffect, useMemo, useState } from 'react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { WalletsApiService } from '@/app/services/api/wallets';
import { ScenarioScopedApiService } from '@/app/services/api/scenario_scoped';
import type { CharacterWallet, Currency } from '@/app/services/types2';
import { useScenarioOptional } from '@/app/components/scenarios/ScenarioContext';
import { WalletPanel } from './WalletPanel';

/** Мастер правит валюты сценария: перекрывают набор плагина по id, можно добавить свои. */
function CurrenciesEditor({ api, onSaved }: { api: WalletsApiService; onSaved: () => void }) {
  const [rows, setRows] = useState<Currency[]>([]);
  const [open, setOpen] = useState(false);
  useEffect(() => {
    if (open) void api.currencies().then(setRows).catch(() => setRows([]));
  }, [api, open]);
  if (!open) {
    return (
      <button type="button" className="text-xs text-gray-400 underline" onClick={() => setOpen(true)}>
        Валюты и курсы сценария…
      </button>
    );
  }
  return (
    <div className="rounded border border-gray-700 p-2 space-y-1 text-xs">
      <div className="text-gray-300">Валюты сценария (курс — сколько базовых единиц в одной)</div>
      {rows.map((r, i) => (
        <div key={i} className="flex items-center gap-1">
          <Input value={r.id} onChange={(e) => setRows((p) => p.map((x, j) => (j === i ? { ...x, id: e.target.value } : x)))} className="h-7 w-24" placeholder="id" />
          <Input value={r.title} onChange={(e) => setRows((p) => p.map((x, j) => (j === i ? { ...x, title: e.target.value } : x)))} className="h-7 flex-1" placeholder="название" />
          <Input type="number" min={1} value={r.rate} onChange={(e) => setRows((p) => p.map((x, j) => (j === i ? { ...x, rate: Number(e.target.value) || 1 } : x)))} className="h-7 w-20" />
          <button type="button" className="text-gray-500 hover:text-red-400" onClick={() => setRows((p) => p.filter((_, j) => j !== i))}>×</button>
        </div>
      ))}
      <div className="flex gap-1">
        <Button type="button" size="sm" variant="outline" className="h-7" onClick={() => setRows((p) => [...p, { id: '', title: '', rate: 1 }])}>+ Валюта</Button>
        <Button type="button" size="sm" className="h-7" onClick={() => void api.setCurrencies(rows.filter((r) => r.id.trim())).then((saved) => { setRows(saved); onSaved(); })}>Сохранить</Button>
        <Button type="button" size="sm" variant="ghost" className="h-7" onClick={() => setOpen(false)}>Закрыть</Button>
      </div>
    </div>
  );
}

/** Вкладка «Кошелёк» в диалоге персонажа сценария. */
export function ScenarioWalletTab({ characterId, readOnly = false }: { characterId: string; readOnly?: boolean }) {
  const ctx = useScenarioOptional() as any;
  const scenarioId: string | null = ctx?.scenarioId ?? null;
  const PluginEditor = ctx?.pluginUI?.WalletDataEditor;
  const api = useMemo(() => (scenarioId ? new WalletsApiService(scenarioId) : null), [scenarioId]);
  const [wallet, setWallet] = useState<CharacterWallet | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [recipients, setRecipients] = useState<{ id: string; name: string }[]>([]);

  const load = useCallback(async () => {
    if (!api) return;
    try {
      setWallet(await api.wallet(characterId));
      setError(null);
    } catch (e: any) {
      setError(e?.message ?? 'Не удалось загрузить кошелёк');
    }
  }, [api, characterId]);

  useEffect(() => {
    void load();
  }, [load]);

  useEffect(() => {
    if (!scenarioId) return;
    void new ScenarioScopedApiService(scenarioId)
      .getCharacters({ limit: 500 })
      .then((rows) => setRecipients(rows.map((c: any) => ({ id: String(c.id), name: c.name }))))
      .catch(() => setRecipients([]));
  }, [scenarioId]);

  if (!api) return <div className="text-xs text-gray-500">Кошелёк есть только у персонажа сценария.</div>;

  const run = (p: Promise<CharacterWallet>) =>
    p.then((w) => { setWallet(w); setError(null); }).catch((e: any) => setError(e?.message ?? 'Не получилось'));

  const actions = {
    onAdjust: (cur: string, amount: number, reason: string) => run(api.adjust(characterId, cur, amount, reason)),
    onTransfer: (to: string, cur: string, amount: number, reason: string) => run(api.transfer(characterId, to, cur, amount, reason)),
    onConvert: (from: string, to: string, amount: number) => run(api.convert(characterId, from, to, amount)),
  };

  const Editor = PluginEditor ?? WalletPanel;
  return (
    <div className="space-y-2">
      {error && <div className="text-xs text-red-400">{error}</div>}
      <Editor wallet={wallet} recipients={recipients} readOnly={readOnly} actions={actions} />
      {!readOnly && <CurrenciesEditor api={api} onSaved={() => void load()} />}
    </div>
  );
}

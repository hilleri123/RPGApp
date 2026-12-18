'use client';

import { useMemo, useState } from 'react';
import { ArrowRightLeft, Coins, Send } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import type { CharacterWallet, Currency } from '@/app/services/types2';

export type WalletActions = {
  /** Мастер: начислить (amount > 0) или списать (amount < 0). Без обработчика блока нет. */
  onAdjust?: (currency: string, amount: number, reason: string) => void;
  onTransfer?: (toCharacterId: string, currency: string, amount: number, reason: string) => void;
  onConvert?: (fromCurrency: string, toCurrency: string, amount: number) => void;
};

/** Сколько получится при обмене; null — если нацело не делится. */
export function convertPreview(amount: number, from?: Currency, to?: Currency): number | null {
  if (!from || !to || !Number.isFinite(amount) || amount <= 0) return null;
  const base = amount * from.rate;
  return base % to.rate === 0 ? base / to.rate : null;
}

function title(currencies: Currency[], id: string): string {
  return currencies.find((c) => c.id === id)?.title ?? id;
}

/**
 * Кошелёк персонажа: остатки, конвертер по курсам (валюты задают правила, мастер правит
 * в сценарии), перевод другому персонажу, начисление мастером и журнал движений.
 */
export function WalletPanel({
  wallet,
  recipients = [],
  readOnly = false,
  actions,
}: {
  wallet: CharacterWallet | null | undefined;
  /** Кому можно перевести (персонажи сессии или сценария). */
  recipients?: { id: string; name: string }[];
  readOnly?: boolean;
  actions: WalletActions;
}) {
  const currencies = wallet?.currencies ?? [];
  const first = currencies[0]?.id ?? '';
  const [convFrom, setConvFrom] = useState('');
  const [convTo, setConvTo] = useState('');
  const [convAmount, setConvAmount] = useState('');
  const [trTo, setTrTo] = useState('');
  const [trCur, setTrCur] = useState('');
  const [trAmount, setTrAmount] = useState('');
  const [trReason, setTrReason] = useState('');
  const [adjCur, setAdjCur] = useState('');
  const [adjAmount, setAdjAmount] = useState('');
  const [adjReason, setAdjReason] = useState('');

  const from = currencies.find((c) => c.id === (convFrom || first));
  const to = currencies.find((c) => c.id === (convTo || currencies[1]?.id || first));
  const preview = useMemo(() => convertPreview(Number(convAmount), from, to), [convAmount, from, to]);
  const others = recipients.filter((r) => String(r.id) !== String(wallet?.character_id));

  if (!wallet) return <div className="text-xs text-gray-500 italic">Кошелёк не найден.</div>;

  const totalBase = currencies.reduce((sum, c) => sum + (wallet.balances[c.id] ?? 0) * c.rate, 0);

  return (
    <div className="space-y-3 text-sm">
      <div className="rounded border border-gray-700 bg-gray-900/40 p-2">
        <div className="flex items-center gap-1.5 text-gray-300 mb-1">
          <Coins className="w-4 h-4" /> Остатки
        </div>
        <div className="flex flex-wrap gap-3">
          {currencies.map((c) => (
            <span key={c.id} className="text-gray-100">
              {c.title}: <b>{wallet.balances[c.id] ?? 0}</b>
            </span>
          ))}
        </div>
        {currencies.length > 1 && (
          <div className="text-[11px] text-gray-500 mt-1">
            Всего в «{currencies.find((c) => c.rate === 1)?.title ?? 'базовой'}»: {totalBase}
          </div>
        )}
      </div>

      {!readOnly && actions.onConvert && currencies.length > 1 && (
        <div className="rounded border border-gray-700 p-2 space-y-1.5">
          <div className="flex items-center gap-1.5 text-gray-300">
            <ArrowRightLeft className="w-4 h-4" /> Обмен
          </div>
          <div className="flex flex-wrap items-center gap-1.5">
            <Input type="number" min={1} value={convAmount} onChange={(e) => setConvAmount(e.target.value)} className="h-8 w-20" />
            <select className="h-8 bg-gray-900 border border-gray-700 rounded px-1" value={from?.id ?? ''} onChange={(e) => setConvFrom(e.target.value)}>
              {currencies.map((c) => <option key={c.id} value={c.id}>{c.title}</option>)}
            </select>
            <span className="text-gray-500">→</span>
            <select className="h-8 bg-gray-900 border border-gray-700 rounded px-1" value={to?.id ?? ''} onChange={(e) => setConvTo(e.target.value)}>
              {currencies.map((c) => <option key={c.id} value={c.id}>{c.title}</option>)}
            </select>
            <span className="text-xs text-gray-400">
              {preview != null ? `= ${preview} ${to?.title ?? ''}` : convAmount ? 'нацело не меняется' : ''}
            </span>
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="h-8"
              disabled={preview == null || !from || !to || from.id === to.id || Number(convAmount) > (wallet.balances[from.id] ?? 0)}
              onClick={() => {
                actions.onConvert?.(from!.id, to!.id, Number(convAmount));
                setConvAmount('');
              }}
            >
              Обменять
            </Button>
          </div>
          <div className="text-[11px] text-gray-500">
            Курсы: {currencies.map((c) => `${c.title} = ${c.rate}`).join(' · ')}
          </div>
        </div>
      )}

      {!readOnly && actions.onTransfer && others.length > 0 && (
        <div className="rounded border border-gray-700 p-2 space-y-1.5">
          <div className="flex items-center gap-1.5 text-gray-300">
            <Send className="w-4 h-4" /> Перевод
          </div>
          <div className="flex flex-wrap items-center gap-1.5">
            <select className="h-8 bg-gray-900 border border-gray-700 rounded px-1" value={trTo} onChange={(e) => setTrTo(e.target.value)}>
              <option value="">кому…</option>
              {others.map((r) => <option key={r.id} value={r.id}>{r.name}</option>)}
            </select>
            <Input type="number" min={1} value={trAmount} onChange={(e) => setTrAmount(e.target.value)} className="h-8 w-20" />
            <select className="h-8 bg-gray-900 border border-gray-700 rounded px-1" value={trCur || first} onChange={(e) => setTrCur(e.target.value)}>
              {currencies.map((c) => <option key={c.id} value={c.id}>{c.title}</option>)}
            </select>
            <Input value={trReason} onChange={(e) => setTrReason(e.target.value)} placeholder="за что" className="h-8 flex-1 min-w-[6rem]" />
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="h-8"
              disabled={!trTo || !(Number(trAmount) > 0) || Number(trAmount) > (wallet.balances[trCur || first] ?? 0)}
              onClick={() => {
                actions.onTransfer?.(trTo, trCur || first, Number(trAmount), trReason);
                setTrAmount('');
                setTrReason('');
              }}
            >
              Перевести
            </Button>
          </div>
        </div>
      )}

      {!readOnly && actions.onAdjust && (
        <div className="rounded border border-amber-900/50 p-2 space-y-1.5">
          <div className="text-gray-300">Начислить / списать (мастер)</div>
          <div className="flex flex-wrap items-center gap-1.5">
            <Input type="number" value={adjAmount} onChange={(e) => setAdjAmount(e.target.value)} placeholder="±" className="h-8 w-20" />
            <select className="h-8 bg-gray-900 border border-gray-700 rounded px-1" value={adjCur || first} onChange={(e) => setAdjCur(e.target.value)}>
              {currencies.map((c) => <option key={c.id} value={c.id}>{c.title}</option>)}
            </select>
            <Input value={adjReason} onChange={(e) => setAdjReason(e.target.value)} placeholder="причина" className="h-8 flex-1 min-w-[6rem]" />
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="h-8"
              disabled={!Number(adjAmount)}
              onClick={() => {
                actions.onAdjust?.(adjCur || first, Number(adjAmount), adjReason);
                setAdjAmount('');
                setAdjReason('');
              }}
            >
              Применить
            </Button>
          </div>
        </div>
      )}

      <div className="space-y-1">
        <div className="text-gray-300">Журнал</div>
        {(wallet.entries ?? []).length === 0 ? (
          <div className="text-xs text-gray-500 italic">Движений нет.</div>
        ) : (
          <ul className="space-y-0.5 text-xs">
            {wallet.entries.map((e) => (
              <li key={e.id} className="flex gap-2">
                <span className={e.amount >= 0 ? 'text-emerald-400' : 'text-rose-400'}>
                  {e.amount >= 0 ? '+' : ''}{e.amount} {title(currencies, e.currency_id)}
                </span>
                <span className="text-gray-400">
                  {e.kind === 'transfer' ? (e.amount >= 0 ? `от ${e.counterparty ?? '?'}` : `→ ${e.counterparty ?? '?'}`)
                    : e.kind === 'convert' ? 'обмен' : 'мастер'}
                </span>
                {e.reason && <span className="text-gray-500 truncate">· {e.reason}</span>}
                <span className="flex-1" />
                {e.created_at && <span className="text-gray-600">{new Date(e.created_at).toLocaleString()}</span>}
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}

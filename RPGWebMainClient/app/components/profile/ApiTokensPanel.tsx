'use client';

import { useCallback, useEffect, useMemo, useState } from 'react';
import { Check, Copy, KeyRound, Loader2, Plus } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { apiTokensApi, type ApiChange, type ApiScope, type ApiToken } from '@/app/services/api/apiTokens';
import { scenariosApiService } from '@/app/services/api/scenario';

const SCOPES: { id: ApiScope; label: string }[] = [
  { id: 'read', label: 'Читать сценарии' },
  { id: 'write', label: 'Создавать и менять объекты' },
  { id: 'comments', label: 'Отвечать на комментарии и закрывать их' },
  { id: 'launched', label: 'Запущенные игры: правки сразу видны за столом' },
];

const LIFETIMES: { days: number | null; label: string }[] = [
  { days: 30, label: '30 дней' },
  { days: 90, label: '90 дней' },
  { days: 365, label: 'Год' },
  { days: null, label: 'Бессрочно' },
];

const ACTIONS: Record<ApiChange['action'], string> = {
  create: 'создано',
  update: 'изменено',
  image: 'новая картинка',
  comment_answer: 'ответ на комментарий',
  comment_done: 'комментарий закрыт',
};

const day = (value: string) => new Date(value).toLocaleDateString('ru-RU');
const moment = (value: string) => new Date(value).toLocaleString('ru-RU', { dateStyle: 'short', timeStyle: 'short' });

function CopyRow({ label, value }: { label: string; value: string }) {
  const [copied, setCopied] = useState(false);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      // Буфер недоступен — текст можно выделить руками.
    }
  };
  return (
    <div>
      <div className="mb-1 text-xs text-gray-400">{label}</div>
      <div className="flex items-start gap-2">
        <code className="min-w-0 flex-1 break-all rounded bg-black/40 px-2 py-1.5 text-xs text-gray-100">{value}</code>
        <Button variant="outline" size="sm" onClick={() => void copy()} title="Скопировать">
          {copied ? <Check className="h-4 w-4 text-green-500" /> : <Copy className="h-4 w-4" />}
        </Button>
      </div>
    </div>
  );
}

function Changes({ tokenId }: { tokenId: string }) {
  const [rows, setRows] = useState<ApiChange[] | null>(null);
  useEffect(() => {
    let gone = false;
    apiTokensApi.changes(tokenId).then((r) => !gone && setRows(r)).catch(() => !gone && setRows([]));
    return () => { gone = true; };
  }, [tokenId]);
  if (!rows) return <Loader2 className="mt-2 h-4 w-4 animate-spin text-gray-500" />;
  if (!rows.length) return <div className="mt-2 text-xs text-gray-500">Пока ничего не менялось</div>;
  return (
    <ul className="mt-2 max-h-64 space-y-1 overflow-y-auto text-xs text-gray-300">
      {rows.map((row) => (
        <li key={row.id}>
          <span className="text-gray-500">{moment(row.created_at)}</span> {row.name || row.kind}: {ACTIONS[row.action]}
          {row.action === 'update' && row.after ? (
            <span className="text-gray-500"> ({Object.keys(row.after).join(', ')})</span>
          ) : null}
        </li>
      ))}
    </ul>
  );
}

/** Токены для внешнего API: выпустить, подключить ИИ, посмотреть изменения, отозвать. */
export function ApiTokensPanel() {
  const [tokens, setTokens] = useState<ApiToken[]>([]);
  const [scenarios, setScenarios] = useState<{ id: string; name: string }[]>([]);
  const [adding, setAdding] = useState(false);
  const [name, setName] = useState('');
  const [scopes, setScopes] = useState<ApiScope[]>(['read', 'write', 'comments']);
  const [only, setOnly] = useState<string[]>([]);
  const [days, setDays] = useState<number | null>(90);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [fresh, setFresh] = useState<string | null>(null);
  const [opened, setOpened] = useState<string | null>(null);
  const [revoking, setRevoking] = useState<string | null>(null);

  const reload = useCallback(
    () => apiTokensApi.list().then(setTokens).catch((e) => setError(e?.message ?? 'Не удалось загрузить токены')),
    [],
  );

  useEffect(() => {
    void reload();
    scenariosApiService.getScenarios().then(setScenarios).catch(() => setScenarios([]));
  }, [reload]);

  const names = useMemo(() => new Map(scenarios.map((s) => [s.id, s.name])), [scenarios]);

  const create = async () => {
    setBusy(true);
    setError(null);
    try {
      const made = await apiTokensApi.create({
        name: name.trim(), scopes, days, scenario_ids: only.length ? only : null,
      });
      setFresh(made.token);
      setAdding(false);
      setName('');
      setOnly([]);
      await reload();
    } catch (e: any) {
      setError(e?.message ?? 'Токен не создан');
    } finally {
      setBusy(false);
    }
  };

  const revoke = async (id: string) => {
    setError(null);
    try {
      await apiTokensApi.revoke(id);
      setRevoking(null);
      await reload();
    } catch (e: any) {
      setError(e?.message ?? 'Токен не отозван');
    }
  };

  const toggle = <T,>(list: T[], value: T) => (list.includes(value) ? list.filter((x) => x !== value) : [...list, value]);
  const origin = typeof window === 'undefined' ? '' : window.location.origin;

  return (
    <div className="mb-8 rounded-xl border border-gray-700 bg-gray-800/60 p-4">
      <div className="mb-1 flex items-center justify-between gap-2">
        <h3 className="flex items-center gap-2 font-bold"><KeyRound className="h-4 w-4" /> Доступ для ИИ</h3>
        {!adding && (
          <Button variant="outline" size="sm" onClick={() => { setAdding(true); setFresh(null); }}>
            <Plus className="mr-1 h-4 w-4" /> Новый токен
          </Button>
        )}
      </div>
      <p className="mb-3 text-sm text-gray-400">
        По токену ИИ читает и заполняет ваши сценарии и разбирает комментарии. Удалять объекты он не
        может, а запущенные игры видит, только если это отмечено у токена.
      </p>

      {error && <div className="mb-3 text-sm text-red-400">{error}</div>}

      {fresh && (
        <div className="mb-4 space-y-3 rounded-lg border border-amber-700/50 bg-amber-950/30 p-3">
          <div className="text-sm text-amber-100">Скопируйте токен сейчас: больше он не покажется.</div>
          <CopyRow label="Токен" value={fresh} />
          <CopyRow
            label="Подключить к Claude Code (команда для терминала)"
            value={`claude mcp add --transport http rpg ${origin}/mcp --header "Authorization: Bearer ${fresh}"`}
          />
          <Button variant="secondary" size="sm" onClick={() => setFresh(null)}>Готово</Button>
        </div>
      )}

      {adding && (
        <div className="mb-4 space-y-3 rounded-lg border border-gray-700 bg-gray-900/60 p-3 text-sm">
          <Input autoFocus placeholder="Название, например «Claude на ноутбуке»" maxLength={80}
            value={name} onChange={(e) => setName(e.target.value)} />
          <div className="space-y-1">
            {SCOPES.map((scope) => (
              <label key={scope.id} className="flex items-center gap-2">
                <input type="checkbox" checked={scopes.includes(scope.id)}
                  onChange={() => setScopes((p) => toggle(p, scope.id))} />
                {scope.label}
              </label>
            ))}
          </div>
          <div>
            <div className="mb-1 text-gray-400">Сценарии: {only.length ? `выбрано ${only.length}` : 'все мои'}</div>
            <div className="max-h-40 space-y-1 overflow-y-auto">
              {scenarios.map((s) => (
                <label key={s.id} className="flex items-center gap-2">
                  <input type="checkbox" checked={only.includes(s.id)} onChange={() => setOnly((p) => toggle(p, s.id))} />
                  {s.name}
                </label>
              ))}
            </div>
          </div>
          <label className="flex items-center gap-2">
            Действует
            <select value={String(days)} onChange={(e) => setDays(e.target.value === 'null' ? null : Number(e.target.value))}
              className="rounded border border-gray-700 bg-gray-900 px-2 py-1">
              {LIFETIMES.map((l) => <option key={String(l.days)} value={String(l.days)}>{l.label}</option>)}
            </select>
          </label>
          <div className="flex gap-2">
            <Button size="sm" disabled={busy || !name.trim() || !scopes.some((s) => s !== 'launched')} onClick={() => void create()}>
              {busy && <Loader2 className="mr-2 h-4 w-4 animate-spin" />} Создать
            </Button>
            <Button variant="ghost" size="sm" onClick={() => setAdding(false)}>Отмена</Button>
          </div>
        </div>
      )}

      {!tokens.length && !adding ? <div className="text-sm text-gray-500">Токенов нет</div> : null}
      <ul className="space-y-2">
        {tokens.map((t) => (
          <li key={t.id} className="rounded bg-gray-800 p-3 text-sm">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="min-w-0">
                <span className="font-medium">{t.name}</span> <code className="text-xs text-gray-500">{t.hint}…</code>
                <div className="text-xs text-gray-400">
                  {t.scopes.includes('launched') ? 'С запущенными играми · ' : ''}
                  {t.scenario_ids ? t.scenario_ids.map((id) => names.get(id) ?? 'удалённый сценарий').join(', ') : 'Все сценарии'}
                  {' · '}{t.expires_at ? `до ${day(t.expires_at)}` : 'бессрочно'}
                  {' · '}{t.last_used_at ? `был в деле ${moment(t.last_used_at)}` : 'ещё не использовался'}
                </div>
              </div>
              <div className="flex gap-2">
                <Button variant="ghost" size="sm" onClick={() => setOpened(opened === t.id ? null : t.id)}>Изменения</Button>
                {revoking === t.id ? (
                  <Button variant="destructive" size="sm" onClick={() => void revoke(t.id)}>Точно отозвать</Button>
                ) : (
                  <Button variant="outline" size="sm" onClick={() => setRevoking(t.id)}>Отозвать</Button>
                )}
              </div>
            </div>
            {opened === t.id && <Changes tokenId={t.id} />}
          </li>
        ))}
      </ul>
    </div>
  );
}

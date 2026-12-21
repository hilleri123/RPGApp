'use client';

import { useEffect, useMemo, useState } from 'react';
import { Loader2, Package, Plus, Search, X } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { masterApplicationApiService } from '@/app/services/api/application';
import { entityPacksApiService, type EntityPack } from '@/app/services/api/entityPacks';
import type { Application, GrantedItem } from '@/app/services/types2';

type TemplateItem = Awaited<ReturnType<typeof entityPacksApiService.listPackItems>>[number];

const ALL = '__all__';

function ItemIcon({ url }: { url?: string | null }) {
  const [broken, setBroken] = useState(false);
  return (
    <div className="flex h-8 w-8 shrink-0 items-center justify-center overflow-hidden rounded bg-gray-700">
      {url && !broken
        ? <img src={url} alt="" className="h-full w-full object-cover" onError={() => setBroken(true)} />
        : <Package className="h-4 w-4 text-gray-400" />}
    </div>
  );
}

/** Выданные предметы одной строкой на предмет: одинаковые выдачи лежат стопкой. */
function groupGranted(granted: GrantedItem[]) {
  const byItem = new Map<string, GrantedItem[]>();
  for (const g of granted) byItem.set(g.item_id, [...(byItem.get(g.item_id) ?? []), g]);
  return Array.from(byItem.values());
}

/** Список предметов персонажа в заявке. Мастер выдаёт и забирает, игрок только смотрит. */
export function GrantedItemsList({
  granted,
  onRevoke,
  busy,
}: {
  granted: GrantedItem[];
  onRevoke?: (g: GrantedItem) => void;
  busy?: string | null;
}) {
  if (!granted.length) return <p className="text-sm text-gray-500">Предметов пока нет.</p>;
  return (
    <ul className="space-y-1.5">
      {groupGranted(granted).map((rows) => {
        const first = rows[0];
        return (
          <li key={first.item_id} className="flex items-center gap-2 rounded bg-gray-900/60 px-2 py-1.5">
            <ItemIcon url={first.item?.icon_url} />
            <div className="min-w-0 flex-1">
              <div className="truncate text-sm text-white">
                {first.item?.name ?? 'Предмет'}
                {rows.length > 1 && <span className="ml-1 text-gray-400">×{rows.length}</span>}
              </div>
            </div>
            {onRevoke && (
              <Button
                size="icon"
                variant="ghost"
                title="Забрать один"
                className="h-7 w-7 text-gray-400 hover:text-red-400"
                disabled={busy === rows[rows.length - 1].id}
                onClick={() => onRevoke(rows[rows.length - 1])}
              >
                <X className="h-4 w-4" />
              </Button>
            )}
          </li>
        );
      })}
    </ul>
  );
}

function GrantFromTemplatesDialog({
  app,
  onClose,
  onGranted,
}: {
  app: Application;
  onClose: () => void;
  onGranted: () => void;
}) {
  const [packs, setPacks] = useState<{ pack: EntityPack; items: TemplateItem[] }[] | null>(null);
  const [packId, setPackId] = useState<string>(ALL);
  const [search, setSearch] = useState('');
  const [busy, setBusy] = useState<string | null>(null);
  const [given, setGiven] = useState<Record<string, number>>({});
  const [error, setError] = useState<string | null>(null);

  // Наборов бывает много, а предметы есть лишь в части из них: грузим всё сразу
  // и показываем только наборы с предметами.
  useEffect(() => {
    let alive = true;
    (async () => {
      try {
        const all = await entityPacksApiService.listForRule(app.rule_id_str);
        const filled = await Promise.all(
          all.map(async (pack) => ({ pack, items: await entityPacksApiService.listPackItems(pack.id).catch(() => []) })),
        );
        if (alive) setPacks(filled.filter((p) => p.items.length > 0));
      } catch (e: any) {
        if (alive) setError(e?.message ?? 'Не удалось загрузить наборы');
      }
    })();
    return () => { alive = false; };
  }, [app.rule_id_str]);

  const allItems = useMemo(() => {
    const seen = new Set<string>();
    return (packs ?? []).flatMap((p) => p.items).filter((it) => !seen.has(it.id) && seen.add(it.id));
  }, [packs]);

  const items = useMemo(() => {
    if (!packs) return null;
    if (packId === ALL) return allItems;
    return packs.find((p) => p.pack.id === packId)?.items ?? [];
  }, [packs, packId, allItems]);

  const visible = useMemo(() => {
    const q = search.trim().toLowerCase();
    return (items ?? []).filter((it) => !q || it.name.toLowerCase().includes(q));
  }, [items, search]);

  const grant = async (list: TemplateItem[], key: string) => {
    setBusy(key);
    setError(null);
    try {
      for (const it of list) {
        await masterApplicationApiService.grantItem(app.id, it.id);
        setGiven((g) => ({ ...g, [it.id]: (g[it.id] ?? 0) + 1 }));
      }
      onGranted();
    } catch (e: any) {
      setError(e?.message ?? 'Не удалось выдать');
    } finally {
      setBusy(null);
    }
  };

  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent className="max-w-3xl border-gray-700 bg-gray-900 text-white">
        <DialogHeader>
          <DialogTitle>Выдать предметы: {app.name}</DialogTitle>
        </DialogHeader>
        {app.items_wish && (
          <div className="mb-3 rounded bg-gray-800 p-2 text-sm text-gray-300">
            <span className="text-xs text-gray-500">Игрок хочет: </span>
            <span className="whitespace-pre-wrap">{app.items_wish}</span>
          </div>
        )}
        {error && <div className="mb-2 text-sm text-red-400">{error}</div>}
        <div className="flex min-h-[320px] flex-col gap-3 md:flex-row">
          <div className="md:w-56 md:shrink-0">
            <div className="mb-1 text-xs text-gray-400">Шаблонные блоки</div>
            {packs === null ? (
              <Loader2 className="h-4 w-4 animate-spin text-gray-400" />
            ) : packs.length === 0 ? (
              <p className="text-sm text-gray-500">В наборах этих правил нет предметов.</p>
            ) : (
              <ul className="max-h-[55vh] space-y-1 overflow-y-auto pr-1">
                {[{ id: ALL, name: 'Все блоки', count: allItems.length },
                  ...packs.map((p) => ({ id: p.pack.id, name: p.pack.name, count: p.items.length }))].map((p) => (
                  <li key={p.id}>
                    <button
                      type="button"
                      onClick={() => setPackId(p.id)}
                      title={p.name}
                      className={`flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm ${
                        p.id === packId ? 'bg-teal-800/60 text-white' : 'text-gray-300 hover:bg-gray-800'
                      }`}
                    >
                      <span className="min-w-0 flex-1 truncate">{p.name}</span>
                      <span className="text-xs text-gray-500">{p.count}</span>
                    </button>
                  </li>
                ))}
              </ul>
            )}
          </div>

          <div className="min-w-0 flex-1 space-y-2">
            <div className="flex gap-2">
              <div className="relative flex-1">
                <Search className="absolute left-2.5 top-1/2 h-4 w-4 -translate-y-1/2 text-gray-500" />
                <Input
                  placeholder="Поиск предмета"
                  value={search}
                  onChange={(e) => setSearch(e.target.value)}
                  className="border-gray-700 bg-gray-800 pl-8"
                />
              </div>
              {packId !== ALL && (
                <Button
                  variant="secondary"
                  disabled={!visible.length || busy !== null}
                  onClick={() => void grant(visible, 'all')}
                  title="Выдать по одному каждого предмета из этого блока"
                >
                  {busy === 'all' ? <Loader2 className="h-4 w-4 animate-spin" /> : `Выдать весь блок (${visible.length})`}
                </Button>
              )}
            </div>
            {items === null ? (
              <Loader2 className="h-4 w-4 animate-spin text-gray-400" />
            ) : (
              <ul className="max-h-[50vh] space-y-1 overflow-y-auto pr-1">
                {visible.map((it) => (
                  <li key={it.id} className="flex items-center gap-2 rounded px-2 py-1 hover:bg-gray-800">
                    <ItemIcon url={it.icon_url} />
                    <div className="min-w-0 flex-1 truncate text-sm">{it.name}</div>
                    {given[it.id] ? <span className="text-xs text-teal-400">выдано ×{given[it.id]}</span> : null}
                    <Button
                      size="sm"
                      variant="outline"
                      className="h-7 border-gray-600 text-xs"
                      disabled={busy !== null}
                      onClick={() => void grant([it], it.id)}
                    >
                      {busy === it.id ? <Loader2 className="h-3 w-3 animate-spin" /> : <Plus className="h-3 w-3" />}
                      Выдать
                    </Button>
                  </li>
                ))}
                {items && !visible.length && <li className="text-sm text-gray-500">Ничего не нашлось.</li>}
              </ul>
            )}
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}

/** Карточка мастера на странице заявки: пожелание игрока и выданные предметы. */
export function GrantedItemsPanel({ app, onChanged }: { app: Application; onChanged: () => void }) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  const revoke = async (g: GrantedItem) => {
    setBusy(g.id);
    setError(null);
    try {
      await masterApplicationApiService.revokeItem(app.id, g.id);
      onChanged();
    } catch (e: any) {
      setError(e?.message ?? 'Не удалось забрать предмет');
    } finally {
      setBusy(null);
    }
  };

  return (
    <Card className="border-gray-700 bg-gray-800">
      <CardHeader className="pb-2">
        <CardTitle className="flex items-center justify-between gap-2 text-sm text-gray-400">
          <span className="flex items-center gap-2"><Package className="h-4 w-4" /> Предметы персонажа</span>
          <Button size="sm" variant="secondary" className="h-7 gap-1 text-xs" onClick={() => setOpen(true)}>
            <Plus className="h-3.5 w-3.5" /> Выдать из шаблонов
          </Button>
        </CardTitle>
      </CardHeader>
      <CardContent className="space-y-3">
        <div className="rounded bg-gray-900 p-2 text-sm">
          <div className="mb-0.5 text-xs text-gray-500">Пожелание игрока</div>
          {app.items_wish
            ? <p className="whitespace-pre-wrap text-gray-300">{app.items_wish}</p>
            : <p className="text-gray-500">Игрок ничего не написал.</p>}
        </div>
        {error && <div className="text-sm text-red-400">{error}</div>}
        <GrantedItemsList granted={app.granted_items ?? []} onRevoke={(g) => void revoke(g)} busy={busy} />
        <p className="text-xs text-gray-500">
          Персонаж получает копию предмета. Она лежит у него и переезжает с ним в следующие игры.
        </p>
      </CardContent>
      {open && <GrantFromTemplatesDialog app={app} onClose={() => setOpen(false)} onGranted={onChanged} />}
    </Card>
  );
}

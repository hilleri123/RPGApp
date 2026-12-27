'use client'

import { useState, useEffect } from 'react';
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogFooter } from "@/components/ui/dialog";
import { Loader2 } from "lucide-react";
import { scenariosApiService } from '@/app/services/api/scenario';
import { useAuth } from '@/app/services/hooks/useAuth';
import type { Scenario, ScenarioCreate } from '@/app/services/types2';
import { RuleSystemSelect } from '@/app/components/rules/RuleSystemSelect';
import { ScenarioLookFields } from '@/app/components/scenarios/ScenarioMark';
import { ThemeTiles } from '@/app/components/theme/ThemePicker';

interface ScenarioModalProps {
  isOpen: boolean;
  onClose: () => void;
  onSave: () => void | Promise<void>;
  scenario: Scenario | null;
  /** Предзаполнить rule_id_str при создании */
  initialRuleId?: string;
  /** Вызывается после успешного создания нового сценария */
  onCreated?: (scenario: Scenario) => void;
}

function isoToLocalInput(value?: string | null) {
  if (!value) return '';
  const d = new Date(value);
  if (Number.isNaN(d.getTime())) return '';

  const pad = (n: number) => String(n).padStart(2, '0');

  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function localInputToIso(value?: string) {
  if (!value) return undefined;
  const d = new Date(value);
  if (Number.isNaN(d.getTime())) return undefined;
  return d.toISOString();
}

export default function ScenarioModal({
  isOpen,
  onClose,
  onSave,
  scenario,
  initialRuleId,
  onCreated,
}: ScenarioModalProps) {
  const { state } = useAuth();
  const { user } = state;

  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  // Сценарий уже создан, а картинка не сохранилась: повтор правит его, а не заводит второй.
  const [created, setCreated] = useState<Scenario | null>(null);
  const [iconFile, setIconFile] = useState<File | null>(null);

  // Правила запущенного сценария закреплены: по нему уже играют. Меняют их в заготовке.
  const rulesFixed = !!scenario?.is_session_snapshot;
  const oldRule = scenario?.rule_id_str || '';

  const [form, setForm] = useState<ScenarioCreate>({
    name: '',
    intro: '',
    max_players: 4,
    rule_id_str: undefined,
    user_id: user?.id,
    scenario_starts_at: undefined,
  });

  useEffect(() => {
    setForm({
      name: scenario?.name || '',
      intro: scenario?.intro || '',
      max_players: scenario?.max_players || 4,
      rule_id_str: scenario?.rule_id_str || initialRuleId || undefined,
      user_id: user?.id,
      scenario_starts_at: scenario?.scenario_starts_at || undefined,
      color: scenario?.color ?? null,
      theme: scenario?.theme ?? null,
    });
    setIconFile(null);
    setCreated(null);
    setError('');
  }, [scenario, user, isOpen, initialRuleId]);

  const handleClose = () => {
    if (created) void onSave(); // сценарий уже есть, список должен его показать
    onClose();
  };

  const handleSubmit = async (e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    setLoading(true);
    setError('');

    try {
      const payload = {
        ...form,
        scenario_starts_at: form.scenario_starts_at || undefined,
      };

      if (scenario) {
        await scenariosApiService.updateScenario(scenario.id, payload, iconFile ?? undefined);
      } else {
        let fresh = created;
        if (!fresh) {
          fresh = await scenariosApiService.createScenario(payload);
          setCreated(fresh);
          // Картинку принимает только правка: новый сценарий сохраняем ещё раз, уже с ней.
          if (iconFile) fresh = await scenariosApiService.updateScenario(fresh.id, payload, iconFile);
        } else {
          fresh = await scenariosApiService.updateScenario(fresh.id, payload, iconFile ?? undefined);
        }
        onCreated?.(fresh);
      }

      if (scenario && oldRule && payload.rule_id_str !== oldRule) {
        // Карточки, схемы и шаблоны на странице ещё от прежних правил: проще открыть её заново.
        window.location.reload();
        return;
      }
      await onSave();
      onClose();
    } catch (err) {
      setError(err instanceof Error && err.message ? err.message : 'Ошибка сохранения сценария');
    } finally {
      setLoading(false);
    }
  };

  return (
    <Dialog open={isOpen} onOpenChange={(open) => !open && handleClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>
            {scenario ? 'Редактировать сценарий' : 'Создать сценарий'}
          </DialogTitle>
        </DialogHeader>

        <form onSubmit={handleSubmit} className="space-y-4">
          <div>
            <Label>Название сценария</Label>
            <Input
              value={form.name}
              onChange={(e) => setForm((f) => ({ ...f, name: e.target.value }))}
              required
            />
          </div>

          <ScenarioLookFields
            name={form.name}
            iconUrl={scenario?.icon_url}
            color={form.color ?? null}
            file={iconFile}
            onFile={setIconFile}
            onColor={(color) => setForm((f) => ({ ...f, color }))}
          />

          <div>
            <Label>Оформление стола</Label>
            <p className="mb-2 text-xs text-gray-400">
              Цвета, украшения и значки в лобби и за столом. Каждый может взять себе другое.
            </p>
            <ThemeTiles value={form.theme ?? null} onChange={(theme) => setForm((f) => ({ ...f, theme }))} />
          </div>

          <div>
            <Label>Описание</Label>
            <Input
              value={form.intro ?? ''}
              onChange={(e) => setForm((f) => ({ ...f, intro: e.target.value }))}
            />
          </div>

          <div>
            <Label>Максимум игроков</Label>
            <Input
              type="number"
              value={form.max_players ?? 4}
              onChange={(e) =>
                setForm((f) => ({ ...f, max_players: Number(e.target.value) }))
              }
              min={1}
              max={100}
            />
          </div>

          <div className="space-y-2">
            <RuleSystemSelect
              label="Система правил"
              placeholder="Выберите систему правил"
              value={form.rule_id_str ?? ''}
              onChange={(val) => setForm((f) => ({ ...f, rule_id_str: val || undefined }))}
              allowEmpty={false}
              disabled={rulesFixed}
            />
            {rulesFixed ? (
              <p className="text-xs text-gray-500">
                По этому сценарию уже играют. Правила меняют в заготовке, а потом запускают её заново.
              </p>
            ) : oldRule && form.rule_id_str !== oldRule ? (
              <p className="rounded-md border border-amber-700/50 bg-amber-950/40 px-3 py-2 text-sm text-amber-100">
                Сменятся только поля правил: у персонажей, NPC, предметов и препятствий они начнутся с чистого листа,
                а между разновидностями GUMSHOE перенесутся. Имена, описания, картинки и связи останутся. Вернёте
                прежнюю систему — вернутся и прежние поля.
              </p>
            ) : null}
          </div>

          <div>
            <Label>Начало сценария</Label>
            <Input
              type="datetime-local"
              value={isoToLocalInput(form.scenario_starts_at)}
              onChange={(e) =>
                setForm((f) => ({
                  ...f,
                  scenario_starts_at: localInputToIso(e.target.value),
                }))
              }
            />
          </div>

          {error && <div className="text-sm text-red-500">{error}</div>}

          <DialogFooter>
            <Button type="button" variant="outline" onClick={handleClose}>
              Отмена
            </Button>
            <Button type="submit" disabled={loading || !form.name.trim() || (!form.rule_id_str && !rulesFixed)}>
              {loading ? <Loader2 className="animate-spin" /> : 'Сохранить'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
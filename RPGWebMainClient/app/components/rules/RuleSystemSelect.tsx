'use client';

import { useEffect, useState } from 'react';
import { Label } from '@/components/ui/label';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { scenariosApiService } from '@/app/services/api/scenario';
import type { RuleSystemInfo } from '@/app/services/types2';

export function RuleSystemSelect({
  value,
  onChange,
  label = 'Система правил',
  placeholder = 'Выберите правило',
  allowEmpty = true,
  disabled = false,
  className,
}: {
  value: string;
  onChange: (ruleId: string) => void;
  label?: string;
  placeholder?: string;
  allowEmpty?: boolean;
  disabled?: boolean;
  className?: string;
}) {
  const [rules, setRules] = useState<RuleSystemInfo[]>([]);

  useEffect(() => {
    void scenariosApiService.getRuleSystems().then(setRules);
  }, []);

  return (
    <div className={className}>
      {label ? <Label className="text-gray-300 mb-1 block">{label}</Label> : null}
      <Select
        value={value || (allowEmpty ? '__none__' : '')}
        disabled={disabled}
        onValueChange={(val) => onChange(val === '__none__' ? '' : val)}
      >
        <SelectTrigger>
          <SelectValue placeholder={placeholder} />
        </SelectTrigger>
        <SelectContent>
          {allowEmpty ? (
            <SelectItem value="__none__">— не выбрано —</SelectItem>
          ) : null}
          {rules.map((rule) => {
            const id = rule.id;
            if (!id) return null;
            return (
              <SelectItem key={id} value={id}>
                {rule.name}
              </SelectItem>
            );
          })}
        </SelectContent>
      </Select>
    </div>
  );
}

export function useRuleSystemLabels() {
  const [labels, setLabels] = useState<Record<string, string>>({});

  useEffect(() => {
    void scenariosApiService.getRuleSystems().then((rules) => {
      const m: Record<string, string> = {};
      for (const r of rules) {
        const id = r.id;
        if (id) m[id] = r.name;
      }
      setLabels(m);
    });
  }, []);

  return (id?: string | null) => (id ? labels[id] ?? id : '—');
}

'use client';

import dynamic from 'next/dynamic';
import { RulesActionHandlerStub, RulesDataEditorStub, RulesDataViewer } from './mock';
import React, { useEffect, useState } from 'react';
import { UI_LOADERS } from './loaders';
import { RulesUI } from './types';
import DefaultActionLaunchButton from '@/app/components/session/common/actions/DefaultActionLaunchButton';
import { WalletPanel } from '@/app/components/common/wallet/WalletPanel';



export function asComponent(x: any) {
  // поддержка require(...) где компонент лежит в default
  return x?.default ?? x;
}


function dynFromRules<P>(
  system: string,
  exportName: string,
  fallback: React.ComponentType<P>
): React.ComponentType<P> {
  const loader = UI_LOADERS[system];

  return dynamic(async () => {
    if (!loader) return fallback as any;

    try {
      const m = await loader();
      const Comp = asComponent(m?.[exportName]) as React.ComponentType<P> | undefined;
      return (Comp ?? fallback) as any;
    } catch {
      return fallback as any;
    }
  }, { ssr: false }) as any;
}


/**
 * Есть ли у системы хоть один из экранов. Пока её код грузится — нет: блок лучше показать чуть позже, чем
 * показать и убрать.
 */
export function useHasRulesScreen(system: string | null | undefined, ...names: (keyof RulesUI)[]): boolean {
  const [has, setHas] = useState(false);
  const wanted = names.join(',');
  useEffect(() => {
    let alive = true;
    setHas(false);
    const loader = system ? UI_LOADERS[system] : undefined;
    loader?.().then(
      (m) => alive && setHas(wanted.split(',').some((name) => Boolean(m?.[name]))),
      () => undefined,
    );
    return () => {
      alive = false;
    };
  }, [system, wanted]);
  return has;
}


export function getRulesUI(system: string): RulesUI | null {
  const Viewer = RulesDataViewer;
  const Editor = RulesDataEditorStub;

  return {
    CharacterDataView: dynFromRules(system, 'CharacterDataView', Viewer),
    CharacterDataEditor: dynFromRules(system, 'CharacterDataEditor', Editor),

    NPCDataView: dynFromRules(system, 'NPCDataView', Viewer),
    NPCDataEditor: dynFromRules(system, 'NPCDataEditor', Editor),

    ItemDataView: dynFromRules(system, 'ItemDataView', Viewer),
    ItemDataEditor: dynFromRules(system, 'ItemDataEditor', Editor),

    LocationDataView: dynFromRules(system, 'LocationDataView', Viewer),
    LocationDataEditor: dynFromRules(system, 'LocationDataEditor', Editor),

    ObstacleDataView: dynFromRules(system, 'ObstacleDataView', Viewer),
    ObstacleDataEditor: dynFromRules(system, 'ObstacleDataEditor', Editor),

    SceneDataView: dynFromRules(system, 'SceneDataView', Viewer),
    SceneDataEditor: dynFromRules(system, 'SceneDataEditor', Editor),

    ScenarioDataView: dynFromRules(system, 'ScenarioDataView', Viewer),
    ScenarioDataEditor: dynFromRules(system, 'ScenarioDataEditor', Editor),

    // Кошелёк с конвертером: свой у правил, иначе общий.
    WalletDataEditor: dynFromRules(system, 'WalletDataEditor', WalletPanel as any),

    ActionHandler: dynFromRules(system, 'ActionHandler', RulesActionHandlerStub),
    ActionLaunchHandler: dynFromRules(system, 'ActionLaunchHandler', DefaultActionLaunchButton),
  };
}

'use client';

import { useState } from 'react';
import Panel from './Panel';

import type { Scene } from '@/app/services/types/session';
import { useHasRulesScreen } from '@/app/rules/uiRegistry';
import { useSessionWebSocket } from '@/app/services/hooks/useSessionWebSocket';
import { useParams } from 'next/navigation';
import { Button } from '@/components/ui/button';
import SceneSessionEditDialog from '../control/dialogs/SceneSessionEditDialog';

type Props = {
  scene: Scene;
};

export default function SceneRulesPanel({ scene }: Props) {
  const params = useParams<{ id: string }>();
  const sessionId = params.id;

  const { rulesUI, session } = useSessionWebSocket(sessionId);
  const SceneDataView = rulesUI?.SceneDataView;
  const SceneDataEditor = rulesUI?.SceneDataEditor;

  const hasScreen = useHasRulesScreen(session?.rule_id_str, 'SceneDataView', 'SceneDataEditor');

  const [open, setOpen] = useState(false);

  const canRenderView = typeof SceneDataView === 'function';
  const canRenderEditor = typeof SceneDataEditor === 'function';

  if (!hasScreen) return null; // у этих правил нет полей сцены

  return (
    <Panel
      title="Сцена (правила)"
      right={
        canRenderEditor ? (
          <Button
            onClick={() => setOpen(true)}
          >
            Редактировать
          </Button>
        ) : null
      }
    >
      {canRenderView ? (
        <SceneDataView scene={scene} players={session?.players ?? []} data={scene.data ?? {}} />
      ) : (
        <div className="text-xs text-white/50">У этих правил нет полей сцены.</div>
      )}
      
      {open ? (
        <SceneSessionEditDialog
          open={open}
          onClose={() => setOpen(false)}
          editingScene={scene}
        />
      ) : null}
    </Panel>
  );
}

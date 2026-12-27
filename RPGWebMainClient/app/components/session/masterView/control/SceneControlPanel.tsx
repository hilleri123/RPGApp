'use client';

import { useState } from 'react';
import { Settings } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { useSessionWebSocket } from '@/app/services/hooks/useSessionWebSocket';
import { useParams } from 'next/navigation';
import { useLoadScenarioTags } from '@/app/services/stores/scenarioTags';
import { SessionSettings } from '@/app/services/types/session';
import { ThemeButton } from '@/app/components/theme/ThemePicker';
import { SessionSettingsDialog } from './SessionSettingsDialog';

export default function SceneControlPanel() {
  const params = useParams<{ id: string }>();
  const sessionId = params.id;

  const { settings, updateSettings, setDefaultSettings, session } = useSessionWebSocket(sessionId);
  const [settingsOpen, setSettingsOpen] = useState(false);
  useLoadScenarioTags(session?.scenario_id ? String(session.scenario_id) : null, settings?.session_tags);

  return (
    <div className="px-4 py-2 border-t border-gray-800 bg-gray-950 flex items-center justify-end gap-2 shrink-0">
      <ThemeButton compact className="h-9 w-9" />
      <Button variant="outline" size="sm" onClick={() => setSettingsOpen(true)}>
        <Settings className="w-4 h-4 mr-1.5" />
        Настройки
      </Button>

      <SessionSettingsDialog
        open={settingsOpen}
        onClose={() => setSettingsOpen(false)}
        settings={settings}
        scenarioId={session?.scenario_id ?? null}
        sessionId={sessionId}
        onSave={async (next: SessionSettings) => {
          await updateSettings(next);
        }}
        onReset={async () => {
          await setDefaultSettings();
        }}
      />
    </div>
  );
}

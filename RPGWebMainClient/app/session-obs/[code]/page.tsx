'use client';

import { ObserverView } from '@/app/components/session-obs/ObserverView';
import { ObserverWsProvider } from '@/app/services/providers/ObserverWsProvider';
import { useParams } from 'next/navigation';
import { TableThemeProvider } from '@/app/components/theme/TableThemeProvider';
import { useStoredTheme } from '@/app/services/hooks/useStoredTheme';
import { observerApiService } from '@/app/services/api/observer';

export default function SessionObserverByCodePage() {
  const params = useParams<{ code: string }>();
  const code = params.code;
  const theme = useStoredTheme(code, observerApiService.getTheme);

  return (
    <ObserverWsProvider code={code}>
      <TableThemeProvider scenarioTheme={theme} scope={[]}>
        <ObserverView />
      </TableThemeProvider>
    </ObserverWsProvider>
  );
}

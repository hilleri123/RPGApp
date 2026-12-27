// app/scenarios/[scenarioId]/layout.tsx
import { ScenarioProvider } from '@/app/components/scenarios/ScenarioContext';
import { ScenarioTheme } from '@/app/components/scenarios/ScenarioTheme';
import { ScenarioCommentButton } from '@/app/components/scenarios/ScenarioCommentButton';
  
export default async function ScenarioLayout({
  children,
  params,
}: {
  children: React.ReactNode;
  params: Promise<{ id: string }>;
}) {
  const { id } = await params;
  return (
    <ScenarioProvider scenarioId={id}>
      <ScenarioTheme>
        {children}
        <ScenarioCommentButton />
      </ScenarioTheme>
    </ScenarioProvider>
  );
}

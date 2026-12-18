import { ScenarioScopedApiService } from './api/scenario_scoped';
import type { EntityKind } from './types2';
import { getCachedRulesSchema, setCachedRulesSchema } from './rulesSchemaCache';

/** Entity kinds used by scenario editor dialogs (schemas are static per scenario). */
export const SCENARIO_RULES_ENTITY_KINDS: EntityKind[] = [
  'character',
  'npc',
  'item',
  'location',
  'obstacle',
  'scene',
];

const inflight = new Map<string, Promise<void>>();

export async function preloadScenarioRulesSchemas(scenarioId: string): Promise<void> {
  const existing = inflight.get(scenarioId);
  if (existing) return existing;

  const job = (async () => {
    const api = new ScenarioScopedApiService(scenarioId);
    const scope = { scope: 'scenario' as const, id: scenarioId };

    await Promise.all(
      SCENARIO_RULES_ENTITY_KINDS.map(async (entity) => {
        if (getCachedRulesSchema(scope, entity)?.schema) return;

        const res = await api.getEntitySchema(entity);
        if (res.schema) {
          setCachedRulesSchema(scope, entity, {
            schema: res.schema,
            etag: res.etag,
          });
        }
      }),
    );
  })().finally(() => {
    inflight.delete(scenarioId);
  });

  inflight.set(scenarioId, job);
  return job;
}

import { BaseApiClient } from './base';
import type { EntityData, ItemContainer } from '@/app/services/types2';

/** Контейнеры предметов в редакторе сценария. В сессии те же действия идут через сокет. */
export class ContainersApiService extends BaseApiClient {
  constructor(private readonly scenarioId: string) {
    super();
  }

  private base(): string {
    return `/scenarios/${this.scenarioId}/containers`;
  }

  list(owner: { characterId?: string; npcId?: string; shared?: boolean }): Promise<ItemContainer[]> {
    return this.get<ItemContainer[]>(this.base(), {
      character_id: owner.characterId,
      npc_id: owner.npcId,
      shared: owner.shared ? true : undefined,
    });
  }

  create(payload: { name: string; character_id?: string; npc_id?: string; open_to_players?: boolean }): Promise<ItemContainer> {
    return this.post<ItemContainer>(this.base(), payload);
  }

  update(containerId: string, payload: { name?: string; open_to_players?: boolean; data?: EntityData }): Promise<ItemContainer> {
    return this.patch<ItemContainer>(`${this.base()}/${containerId}`, payload);
  }

  remove(containerId: string): Promise<{ ok: boolean }> {
    return this.delete<{ ok: boolean }>(`${this.base()}/${containerId}`);
  }

  /** Положить предмет или часть стопки (qty) в контейнер. Предметы одного шаблона складываются. */
  putItem(containerId: string, itemId: string, qty?: number): Promise<ItemContainer> {
    return this.post<ItemContainer>(`${this.base()}/${containerId}/items`, { item_id: itemId, qty });
  }
}

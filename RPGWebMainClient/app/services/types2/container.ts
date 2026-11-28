import type { UUID } from './common';
import type { EntityData } from './entities';
import type { GameItemOut } from './item';

/** Предмет в контейнере: сам предмет и количество в стопке. */
export interface ContainerItem extends GameItemOut {
  data?: EntityData;
  qty: number;
  equipped?: boolean;
  /** В теле объекта сессии id предмета приходит ещё и как item_id. */
  item_id?: UUID;
  stack_key?: UUID | null;
}

/**
 * Контейнер предметов. Владелец — персонаж или НПС; у общего контейнера владельца нет,
 * и мастер может открыть его всем игрокам. Своя data обрабатывается плагином правил.
 */
export interface ItemContainer {
  id: UUID;
  scenario_id?: UUID | null;
  name: string;
  data: EntityData;
  owner_type?: 'character' | 'npc' | null;
  owner_id?: UUID | null;
  open_to_players: boolean;
  is_default: boolean;
  sort_order?: number;
  items: ContainerItem[];
}

import type { UUID } from './common';

/** Валюта: курс — сколько базовых единиц в одной единице этой валюты. */
export interface Currency {
  id: string;
  title: string;
  rate: number;
}

export interface WalletEntry {
  id: UUID;
  currency_id: string;
  /** Плюс — приход, минус — расход этого кошелька. */
  amount: number;
  kind: 'adjust' | 'transfer' | 'convert' | string;
  reason: string;
  counterparty?: string | null;
  operation_id: UUID;
  created_at?: string | null;
}

export interface CharacterWallet {
  id: UUID;
  character_id: UUID;
  version?: number;
  data: Record<string, any>;
  balances: Record<string, number>;
  currencies: Currency[];
  entries: WalletEntry[];
}

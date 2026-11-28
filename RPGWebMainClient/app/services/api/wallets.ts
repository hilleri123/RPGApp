import { BaseApiClient } from './base';
import type { CharacterWallet, Currency } from '@/app/services/types2';

/** Кошельки и валюты сценария в редакторе. В сессии те же операции идут через сокет. */
export class WalletsApiService extends BaseApiClient {
  constructor(private readonly scenarioId: string) {
    super();
  }

  currencies(): Promise<Currency[]> {
    return this.get<Currency[]>(`/scenarios/${this.scenarioId}/currencies`);
  }

  setCurrencies(rows: Currency[]): Promise<Currency[]> {
    return this.put<Currency[]>(`/scenarios/${this.scenarioId}/currencies`, rows);
  }

  wallet(characterId: string): Promise<CharacterWallet> {
    return this.get<CharacterWallet>(`/scenarios/${this.scenarioId}/characters/${characterId}/wallet`);
  }

  adjust(characterId: string, currency: string, amount: number, reason = ''): Promise<CharacterWallet> {
    return this.post<CharacterWallet>(`/scenarios/${this.scenarioId}/characters/${characterId}/wallet/adjust`, { currency, amount, reason });
  }

  transfer(characterId: string, toCharacterId: string, currency: string, amount: number, reason = ''): Promise<CharacterWallet> {
    return this.post<CharacterWallet>(`/scenarios/${this.scenarioId}/characters/${characterId}/wallet/transfer`, {
      to_character_id: toCharacterId, currency, amount, reason,
    });
  }

  convert(characterId: string, fromCurrency: string, toCurrency: string, amount: number): Promise<CharacterWallet> {
    return this.post<CharacterWallet>(`/scenarios/${this.scenarioId}/characters/${characterId}/wallet/convert`, {
      from_currency: fromCurrency, to_currency: toCurrency, amount,
    });
  }
}

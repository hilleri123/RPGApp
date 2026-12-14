'use client';

import { useMemo } from 'react';
import { useSessionWebSocket } from '@/app/services/hooks/useSessionWebSocket';
import type { CharacterWallet } from '@/app/services/types2';
import { WalletPanel } from './WalletPanel';

/** Кошелёк в сессии: игроку — свой, мастеру — любого персонажа (characterId). */
export function SessionWalletPanel({
  sessionId,
  characterId,
  pluginEditor,
}: {
  sessionId: string;
  characterId: string;
  pluginEditor?: React.ComponentType<any>;
}) {
  const { wallets, characters, isMaster, walletAdjust, walletTransfer, walletConvert } = useSessionWebSocket(sessionId) as any;
  const wallet: CharacterWallet | undefined = useMemo(
    () => (wallets ?? []).find((w: CharacterWallet) => String(w.character_id) === String(characterId)),
    [wallets, characterId],
  );
  const recipients = useMemo(
    () => (characters ?? []).map((c: any) => ({ id: String(c.id), name: c.name })),
    [characters],
  );
  const Editor = pluginEditor ?? WalletPanel;
  return (
    <Editor
      wallet={wallet}
      recipients={recipients}
      actions={{
        onAdjust: isMaster ? (cur: string, amount: number, reason: string) => walletAdjust(characterId, cur, amount, reason) : undefined,
        onTransfer: (to: string, cur: string, amount: number, reason: string) => walletTransfer(to, cur, amount, reason, characterId),
        onConvert: (from: string, to: string, amount: number) => walletConvert(from, to, amount, characterId),
      }}
    />
  );
}

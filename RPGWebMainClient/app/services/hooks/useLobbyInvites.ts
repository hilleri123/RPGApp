'use client';

import { useEffect, useSyncExternalStore } from 'react';
import { lobbyApiService } from '@/app/services/api/lobby';
import type { LobbyPreview } from '@/app/services/types/lobby';

const POLL_MS = 60_000;

type InvitesState = {
  lobbies: LobbyPreview[];
  loaded: boolean;
};

const EMPTY: InvitesState = { lobbies: [], loaded: false };

let state: InvitesState = EMPTY;
const listeners = new Set<() => void>();
let timer: ReturnType<typeof setInterval> | null = null;
let inflight: Promise<void> | null = null;
let users = 0;

function emit() {
  listeners.forEach((listener) => listener());
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

function getSnapshot() {
  return state;
}

async function refresh() {
  if (inflight) return inflight;
  inflight = (async () => {
    try {
      const lobbies = await lobbyApiService.getLobbies();
      state = { lobbies, loaded: true };
      emit();
    } catch {
      if (!state.loaded) {
        state = { lobbies: state.lobbies, loaded: true };
        emit();
      }
    } finally {
      inflight = null;
    }
  })();
  return inflight;
}

function onVisible() {
  if (document.visibilityState === 'visible') void refresh();
}

function retain() {
  users += 1;
  if (users === 1) {
    void refresh();
    timer = setInterval(() => {
      if (document.visibilityState === 'visible') void refresh();
    }, POLL_MS);
    document.addEventListener('visibilitychange', onVisible);
  }
  return () => {
    users -= 1;
    if (users <= 0) {
      users = 0;
      if (timer) clearInterval(timer);
      timer = null;
      document.removeEventListener('visibilitychange', onVisible);
    }
  };
}

/**
 * Лобби, куда человека пригласили, а он ещё не зашёл. Зашёл — приглашение
 * пропадает само: он уже в участниках. Опрос один на всех, раз в минуту
 * и при возвращении на вкладку.
 */
export function useLobbyInvites(userId: string | null | undefined): { invites: LobbyPreview[]; loaded: boolean } {
  const snapshot = useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  useEffect(() => {
    if (!userId) return;
    return retain();
  }, [userId]);
  if (!userId) return { invites: [], loaded: false };
  const invites = snapshot.lobbies.filter(
    (l) => l.is_invited && l.master_id !== userId && !(l.member_ids ?? []).includes(userId),
  );
  return { invites, loaded: snapshot.loaded };
}

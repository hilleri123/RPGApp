import { ApiError, BaseApiClient } from './base';

export type TableUtterance = {
  id: string;
  participant_id: string | null;
  text: string;
  confidence: number | null;
  real_started_at: string;
  real_ended_at: string;
  game_time: string | null;
  provider: string;
};

export type TableParticipant = {
  id: string;
  jitsi_id: string;
  display_name: string;
  /** «master», «character:<id>», «observer:<код>» или пусто. */
  bind: string;
  bind_label: string;
};

export type TableRecap = {
  id: string;
  text: string;
  images: { paragraph?: string; prompt?: string; url?: string | null; error?: string | null }[];
  created_at?: string;
};

export type TableSpeaker = {
  participant_id: string;
  display_name: string;
  bytes: number;
  seconds: number;
};

/** Запись одного захода бота: то, что уже доехало до ядра. */
export type TableRun = {
  id: string;
  created_at?: string;
  room_url: string;
  status: string;
  status_label: string;
  status_detail: string | null;
  stats: { bytes: number; participants: TableSpeaker[] };
  participants: TableParticipant[];
  utterances: TableUtterance[];
  recap: TableRecap | null;
  music?: { path: string; started_at?: string; ended_at?: string; position_start: number; position_end: number }[];
};

/** Комната прямо сейчас, из сервиса стола. */
export type TableRoom = {
  room_url: string;
  has_password: boolean;
  music_enabled: boolean;
  auto_connect: boolean;
  inside: boolean;
  warning: string;
  table: null | {
    id: string;
    room_url: string;
    status: string;
    status_label: string;
    status_detail: string;
    test_report: string;
    created_at: string;
    bytes: number;
    participants: (TableParticipant & { bytes: number; seconds: number })[];
  };
};

export type TableRoomPatch = Partial<{
  room_url: string;
  password: string;
  music_enabled: boolean;
  auto_connect: boolean;
  inside: boolean;
}>;

type Ticket = { url: string; token: string; expires_in: number };

class TableApiService extends BaseApiClient {
  ticket(kind: 'session' | 'lobby', id: string): Promise<Ticket> {
    return this.post(kind === 'session' ? `/sessions/${id}/table/ticket` : `/lobbies/${id}/table/ticket`);
  }

  runs(sessionId: string): Promise<TableRun[]> {
    return this.get<TableRun[]>(`/sessions/${sessionId}/table/runs`);
  }

  archive(scenarioId: string): Promise<{ approaches: { id: string; name: string; created_at?: string; runs: TableRun[] }[] }> {
    return this.get(`/scenarios/${scenarioId}/table-archive`);
  }

  recap(sessionId: string): Promise<TableRecap> {
    return this.request<TableRecap>(`/sessions/${sessionId}/table/recap`, {
      method: 'POST',
      timeout: 180000,
    });
  }
}

export const tableApi = new TableApiService();

const SILENT = 'Сервис переговорки не отвечает. Игра идёт без него, музыка — в браузерах.';

/**
 * Комната стола. Ею управляет отдельный сервис: ядро даёт его адрес и пропуск в одну
 * комнату, дальше браузер ходит туда сам. Где сервис живёт — на этом сайте или на
 * поддомене, — клиент узнаёт только из пропуска.
 */
export class TableRoomClient {
  private ticket: Promise<Ticket> | null = null;
  private freshUntil = 0;

  constructor(private kind: 'session' | 'lobby', private id: string) {}

  private pass(): Promise<Ticket> {
    if (!this.ticket || Date.now() > this.freshUntil) {
      this.freshUntil = Infinity;
      const asked = tableApi.ticket(this.kind, this.id);
      this.ticket = asked;
      asked.then(
        (done) => { if (this.ticket === asked) this.freshUntil = Date.now() + (done.expires_in - 60) * 1000; },
        () => { if (this.ticket === asked) this.ticket = null; },
      );
    }
    return this.ticket;
  }

  private async call(method: string, path: string, body?: unknown, again = true): Promise<TableRoom> {
    const { url, token } = await this.pass();
    let response: Response;
    try {
      response = await fetch(`${url}${path}`, {
        method,
        headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
        body: body === undefined ? undefined : JSON.stringify(body),
        credentials: 'omit',
        signal: AbortSignal.timeout(10000),
      });
    } catch {
      throw new ApiError(SILENT, 0, 'TABLE_SILENT');
    }
    if (response.status === 401 && again) {
      this.ticket = null;
      return this.call(method, path, body, false);
    }
    const answer = await response.json().catch(() => null);
    if (response.ok && answer) return answer as TableRoom;
    throw new ApiError(answer?.detail || SILENT, response.status);
  }

  view() {
    return this.call('GET', '/room');
  }

  change(patch: TableRoomPatch) {
    return this.call('PATCH', '/room', patch);
  }

  test() {
    return this.call('POST', '/room/test');
  }

  bind(participantId: string, bind: string, label: string) {
    return this.call('PATCH', `/room/participants/${participantId}`, { bind, bind_label: label });
  }
}

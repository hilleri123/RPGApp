import { BaseApiClient, toWebSocketUrl } from './base';
import { GameSessionPreview } from '../types/session';
import { SessionFinishResponse } from '../types/campaign';
import { withTestPlayer } from '../testPlayer';

export class SessionApiService extends BaseApiClient {
  private readonly endpoint = '/session';

  async getSessions(params?: {
    skip?: number;
    limit?: number;
    search?: string;
  }): Promise<GameSessionPreview[]> {
    return this.get<GameSessionPreview[]>(this.endpoint, params);
  }

  async getVisible(
    sessionId: string,
  ): Promise<{ object_type: string; object_id: string; body: any }[]> {
    return this.get(`${this.endpoint}/${sessionId}/visible`);
  }

  async getObjects(
    sessionId: string,
    ids: string,
  ): Promise<{ object_type: string; object_id: string; body: any }[]> {
    return this.get(`${this.endpoint}/${sessionId}/objects`, { ids });
  }

  async closeSession(session_id: string, forced: boolean = false): Promise<SessionFinishResponse> {
    return this.post<SessionFinishResponse>(`${this.endpoint}/${session_id}/finish`, { forced });
  }

  /** Тема оформления сценария этой игры. */
  getTheme = (sessionId: string): Promise<{ theme: string | null }> =>
    this.get(`${this.endpoint}/${sessionId}/theme`);

  openWebSocket(sessionId: string): WebSocket {
    return new WebSocket(toWebSocketUrl(withTestPlayer(`${this.baseURL}${this.endpoint}/ws/${sessionId}`)));
  }
}

export const sessionApiService = new SessionApiService();

import { BaseApiClient } from './base';

export type ApiScope = 'read' | 'write' | 'comments' | 'launched';

export type ApiToken = {
  id: string;
  name: string;
  hint: string;
  scopes: ApiScope[];
  scenario_ids: string[] | null;
  created_at: string;
  expires_at: string | null;
  last_used_at: string | null;
};

export type ApiTokenCreate = {
  name: string;
  scopes: ApiScope[];
  scenario_ids: string[] | null;
  days: number | null;
};

export type ApiChange = {
  id: string;
  scenario_id: string;
  kind: string;
  entity_id: string;
  name: string | null;
  action: 'create' | 'update' | 'image' | 'comment_answer' | 'comment_done';
  before: Record<string, unknown> | null;
  after: Record<string, unknown> | null;
  created_at: string;
};

class ApiTokensApi extends BaseApiClient {
  list(): Promise<ApiToken[]> {
    return this.get<ApiToken[]>('/api-tokens');
  }

  create(data: ApiTokenCreate): Promise<ApiToken & { token: string }> {
    return this.post<ApiToken & { token: string }>('/api-tokens', data);
  }

  async revoke(id: string): Promise<void> {
    await this.delete<void>(`/api-tokens/${id}`);
  }

  changes(id: string): Promise<ApiChange[]> {
    return this.get<ApiChange[]>(`/api-tokens/${id}/changes`);
  }
}

export const apiTokensApi = new ApiTokensApi();

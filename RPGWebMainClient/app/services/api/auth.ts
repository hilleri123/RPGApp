import { BaseApiClient } from './base';
import { LoginRequest, RegisterRequest, AuthResponse, User } from '../types/auth';
import { refreshAccessToken } from './tokenRefresh';
import { testPlayer } from '../testPlayer';

export class AuthApiService extends BaseApiClient {
  private readonly USER_KEY = 'current_user';

  constructor() {
    super();
  }

  // Куку ставит бэкенд, но тело ответа не доказывает, что браузер её сохранил
  // (в окне Telegram он мог её выбросить). Пока /auth/me не ответит 200,
  // пользователя не пишем: иначе экран рисует вход, а лобби и сокет получают «Не авторизован».
  private async confirmStoredSession(authData: AuthResponse): Promise<AuthResponse> {
    const response = await fetch(`${this.baseURL}/auth/me`, {
      method: 'GET',
      credentials: 'include',
    });
    if (response.status === 401) {
      this.clearUser();
      throw new Error('Браузер не сохранил сессию');
    }
    if (!response.ok) {
      throw new Error('Не удалось проверить сессию');
    }
    const user = (await response.json()) as User;
    this.setUser(user);
    return { ...authData, user };
  }

  async linkLogin(token: string): Promise<AuthResponse> {
    const response = await fetch(`${this.baseURL}/auth/link`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token }),
      credentials: 'include',
    });

    if (!response.ok) {
      const errorData = await response.json().catch(() => ({ detail: 'Ссылка устарела' }));
      throw new Error(errorData.detail || 'Ссылка устарела');
    }

    const authData = await response.json();
    return this.confirmStoredSession(authData);
  }

  async telegram_login(initData: string): Promise<AuthResponse> {
    const response = await fetch(`${this.baseURL}/auth/telegram`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ initData }),
      credentials: 'include',
    });

    if (!response.ok) {
      const errorData = await response.json().catch(() => ({ detail: 'Ошибка входа' }));
      throw new Error(errorData.detail || 'Неверные учетные данные');
    }

    const authData = await response.json();
    return this.confirmStoredSession(authData);
  }

  async login(credentials: LoginRequest): Promise<AuthResponse> {
    const formData = new FormData();
    formData.append('username', credentials.username);
    formData.append('password', credentials.password);

    const response = await fetch(`${this.baseURL}/auth/login`, {
      method: 'POST',
      body: formData,
      credentials: 'include', // бэкенд поставит httpOnly cookie сам
    });

    if (!response.ok) {
      const errorData = await response.json().catch(() => ({ detail: 'Ошибка входа' }));
      throw new Error(errorData.detail || 'Неверные учетные данные');
    }

    const authData = await response.json();
    return this.confirmStoredSession(authData);
  }

  async register(userData: RegisterRequest): Promise<User> {
    const response = await this.post<{ data: User }>('/auth/register', userData);
    return response.data;
  }

  async getCurrentUser(): Promise<User> {
    // credentials: 'include' должен быть в BaseApiClient по умолчанию
    return this.get<User>('/auth/me');
  }

  async refreshToken(): Promise<void> {
    await refreshAccessToken(this.baseURL);
  }

  async logout(): Promise<void> {
    // Куки общие: выход подставного игрока вывел бы самого мастера.
    if (testPlayer()) return;
    try {
      await fetch(`${this.baseURL}/auth/logout`, {
        method: 'POST',
        credentials: 'include',
      });
    } finally {
      this.clearUser(); // только данные пользователя
    }
  }

  // Проверка: жив ли пользователь в памяти (не токен!)
  // Реальную валидность проверяем запросом к /auth/me
  isAuthenticated(): boolean {
    return !!this.getCurrentUserFromStorage();
  }

  hasRefreshToken(): boolean {
    // Мы не можем читать httpOnly cookie из JS — это намеренно
    // Просто пробуем refresh и смотрим на результат
    return true; // всегда пробуем, бэк вернёт 401 если нет
  }

  getCurrentUserFromStorage(): User | null {
    if (typeof window === 'undefined' || testPlayer()) return null;
    try {
      const userStr = localStorage.getItem(this.USER_KEY);
      return userStr ? JSON.parse(userStr) : null;
    } catch {
      return null;
    }
  }

  private setUser(user: User): void {
    if (typeof window !== 'undefined' && !testPlayer()) {
      localStorage.setItem(this.USER_KEY, JSON.stringify(user));
    }
  }

  /** Забыть пользователя в браузере, не трогая серверные куки. */
  public forgetUser(): void {
    this.clearUser();
  }

  private clearUser(): void {
    if (typeof window !== 'undefined' && !testPlayer()) {
      localStorage.removeItem(this.USER_KEY);
    }
  }

  // getToken больше не нужен для localStorage —
  // но если BaseApiClient требует его для Authorization header,
  // возвращаем null и полагаемся на cookie
  getToken(): string | null {
    return null;
  }

  // auth.ts
  public saveUser(user: User): void {
    if (typeof window !== 'undefined' && !testPlayer()) {
      localStorage.setItem(this.USER_KEY, JSON.stringify(user));
    }
  }
}

export const authApiService = new AuthApiService();
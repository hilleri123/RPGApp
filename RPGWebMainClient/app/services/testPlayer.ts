/**
 * Окно подставного игрока пробной игры (go/internal/core/testtable.go). Все окна мастера живут на одних
 * куках, поэтому такое окно называет своего игрока само: параметром в адресе, а дальше — в каждом запросе.
 * Игрок принадлежит окну, пока оно открыто: в общее хранилище браузера он не пишется.
 */
export const TEST_PLAYER_PARAM = 'test_player';

const current: string | null =
  typeof window === 'undefined' ? null : new URLSearchParams(window.location.search).get(TEST_PLAYER_PARAM);

/** id подставного игрока этого окна; null — обычное окно. */
export function testPlayer(): string | null {
  return current;
}

export function testPlayerHeaders(): Record<string, string> {
  return current ? { 'X-Test-Player': current } : {};
}

/** Сокету заголовок не поставить: игрок идёт в адресе. */
export function withTestPlayer(url: string): string {
  return current ? `${url}${url.includes('?') ? '&' : '?'}${TEST_PLAYER_PARAM}=${encodeURIComponent(current)}` : url;
}

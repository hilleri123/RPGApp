// Кусок трека (заготовка): играет от start до end, по кругу или один раз.
// Позиция плеера — место в файле, как на сервере.

export type Cut = { start: number; end: number | null; loop: boolean };

export const wholeTrack = (loop: boolean): Cut => ({ start: 0, end: null, loop });

export function cutOf(x: { start_sec?: number | null; end_sec?: number | null; loop: boolean }): Cut {
  return { start: x.start_sec ?? 0, end: x.end_sec ?? null, loop: x.loop };
}

/** Место в файле → место внутри куска: по кругу снова с начала куска, один раз — не дальше конца. */
export function withinCut(pos: number, cut: Cut, duration?: number | null): number {
  pos = Math.max(pos, cut.start);
  const end = cut.end ?? duration ?? null;
  if (end == null || end <= cut.start || pos < end) return pos;
  if (!cut.loop) return end;
  return cut.start + ((pos - cut.start) % (end - cut.start));
}

/**
 * Следит, чтобы элемент играл только кусок: на конце куска возвращает к началу или
 * останавливает. Возвращает функцию, которая снимает слежку.
 */
export function watchCut(el: HTMLAudioElement, cut: Cut, onEnd?: () => void): () => void {
  // Целый трек по кругу браузер крутит сам и без шва.
  el.loop = cut.loop && cut.end == null && cut.start === 0;
  let stopped = false;
  const tick = () => {
    if (stopped) return;
    if (!el.paused) {
      if (el.currentTime < cut.start - 0.25) el.currentTime = cut.start;
      const end = cut.end ?? (cut.start > 0 && cut.loop && Number.isFinite(el.duration) ? el.duration : null);
      if (end != null && el.currentTime >= end - 0.02) {
        if (cut.loop) {
          el.currentTime = cut.start;
        } else {
          el.pause();
          onEnd?.();
        }
      }
    }
  };
  const timer = window.setInterval(tick, 40);
  const ended = () => {
    if (cut.loop && !el.loop) {
      el.currentTime = cut.start;
      el.play().catch(() => {});
    } else {
      onEnd?.();
    }
  };
  el.addEventListener('ended', ended);
  return () => {
    stopped = true;
    window.clearInterval(timer);
    el.removeEventListener('ended', ended);
  };
}

/** «1:23.5», «83.5» или «1:02:03» → секунды; null — не разобрать. */
export function parseTime(text: string): number | null {
  const t = text.trim().replace(',', '.');
  if (!t) return null;
  const parts = t.split(':');
  if (parts.length > 3 || parts.some((p) => p === '' || !/^\d+(\.\d+)?$/.test(p))) return null;
  return parts.reduce((acc, p) => acc * 60 + Number(p), 0);
}

export function fmtTime(sec: number | null | undefined): string {
  if (sec == null || !Number.isFinite(sec)) return '';
  const m = Math.floor(sec / 60);
  const s = sec - m * 60;
  const whole = Math.floor(s);
  const tenth = Math.round((s - whole) * 10);
  const sec2 = tenth === 10 ? whole + 1 : whole;
  const frac = tenth === 10 || tenth === 0 ? '' : `.${tenth}`;
  return `${m}:${String(sec2).padStart(2, '0')}${frac}`;
}

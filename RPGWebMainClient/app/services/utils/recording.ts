/** Вес и длительность записи — как их видит мастер. */
export function formatWeight(bytes: number) {
  const mb = bytes / (1024 * 1024);
  if (mb < 0.1) return `${Math.max(bytes / 1024, 0).toFixed(0)} КБ`;
  return `${mb.toFixed(1)} МБ`;
}

export function formatTalk(seconds: number) {
  const whole = Math.max(0, Math.round(seconds));
  const minutes = Math.floor(whole / 60);
  const rest = whole % 60;
  if (minutes <= 0) return `${rest} с`;
  return `${minutes} мин ${rest} с`;
}

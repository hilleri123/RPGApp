/**
 * Что было под рукой в момент комментария: элемент под курсором и поле в фокусе
 * с введённым текстом. Снимается синхронно, до снимка экрана и до открытия формы,
 * пока наведение и фокус ещё на месте.
 */

let pointer: { x: number; y: number } | null = null;
let tracking = false;

export function trackPointer() {
  if (tracking || typeof window === 'undefined') return;
  tracking = true;
  window.addEventListener(
    'pointermove',
    (e) => {
      pointer = { x: e.clientX, y: e.clientY };
    },
    { capture: true, passive: true },
  );
}

function short(s: string | null | undefined, n: number) {
  const t = (s ?? '').replace(/\s+/g, ' ').trim();
  return t.length > n ? `${t.slice(0, n)}…` : t;
}

function selector(el: Element): string {
  const parts: string[] = [];
  let cur: Element | null = el;
  while (cur && cur !== document.body && parts.length < 6) {
    let part = cur.tagName.toLowerCase();
    if (cur.id) part += `#${cur.id}`;
    const cls = Array.from(cur.classList).slice(0, 3);
    if (cls.length) part += `.${cls.join('.')}`;
    parts.unshift(part);
    cur = cur.parentElement;
  }
  return parts.join(' > ');
}

export function describeElement(el: Element | null): Record<string, any> | null {
  if (!el || el === document.body || el === document.documentElement) return null;
  const h = el as HTMLElement;
  const out: Record<string, any> = {
    selector: selector(el),
    text: short(h.innerText ?? el.textContent, 200),
  };
  for (const attr of ['role', 'aria-label', 'title', 'name', 'placeholder', 'type', 'href', 'data-state']) {
    const v = el.getAttribute(attr);
    if (v) out[attr] = short(v, 200);
  }
  return out;
}

function describeFocus(): Record<string, any> | null {
  const el = document.activeElement;
  const info = describeElement(el);
  if (!info || !el) return null;
  if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) {
    if (el instanceof HTMLInputElement && el.type === 'password') {
      info.value = '(пароль не сохраняем)';
    } else {
      info.value = short(el.value, 2000);
      info.selection = [el.selectionStart, el.selectionEnd];
    }
  } else if (el instanceof HTMLSelectElement) {
    info.value = el.value;
  } else if ((el as HTMLElement).isContentEditable) {
    info.value = short((el as HTMLElement).innerText, 2000);
  }
  return info;
}

export type DevFeedbackMoment = {
  trigger: 'hotkey' | 'button';
  pointer: { x: number; y: number; element: Record<string, any> | null } | null;
  focus: Record<string, any> | null;
  selection: string | null;
};

export function captureMoment(trigger: DevFeedbackMoment['trigger']): DevFeedbackMoment {
  const at = pointer;
  const selection = short(window.getSelection?.()?.toString(), 1000) || null;
  return {
    trigger,
    pointer: at ? { ...at, element: describeElement(document.elementFromPoint(at.x, at.y)) } : null,
    focus: describeFocus(),
    selection,
  };
}

/** Кольцо там, где стоял курсор: сам курсор в снимок не попадает. */
export async function markPointer(screenshot: string | null, at: { x: number; y: number } | null): Promise<string | null> {
  if (!screenshot || !at) return screenshot;
  try {
    const img = new Image();
    img.src = screenshot;
    await img.decode();
    const canvas = document.createElement('canvas');
    canvas.width = img.width;
    canvas.height = img.height;
    const ctx = canvas.getContext('2d');
    if (!ctx) return screenshot;
    ctx.drawImage(img, 0, 0);
    const k = img.width / window.innerWidth;
    const x = at.x * k;
    const y = at.y * k;
    ctx.lineWidth = 3 * k;
    ctx.strokeStyle = 'rgba(239, 68, 68, 0.95)';
    ctx.beginPath();
    ctx.arc(x, y, 14 * k, 0, Math.PI * 2);
    ctx.stroke();
    ctx.fillStyle = 'rgba(239, 68, 68, 0.95)';
    ctx.beginPath();
    ctx.arc(x, y, 3 * k, 0, Math.PI * 2);
    ctx.fill();
    return canvas.toDataURL('image/png');
  } catch {
    return screenshot;
  }
}

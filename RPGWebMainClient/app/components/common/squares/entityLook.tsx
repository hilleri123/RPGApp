import React from 'react';
import { TYPE_COLORS, TYPE_ICONS, getNpcStyle } from '@/lib/constants';

/** Как выглядит квадрат сущности: заливка, рамка-орнамент и картинка внутри. */
export type EntityLook = { color: string; ornament?: string; icon: React.ReactNode };

type Opts = { isFullSize?: boolean };

function picture(name: string, img?: string | null, iconUrl?: string | null, { isFullSize }: Opts = {}) {
  if (isFullSize && img) {
    // eslint-disable-next-line @next/next/no-img-element
    return <img src={img} alt={name} className="w-12 h-12 object-cover rounded-lg shadow" />;
  }
  if (iconUrl) {
    // eslint-disable-next-line @next/next/no-img-element
    return <img src={iconUrl} alt={name} className="w-8 h-8 object-contain rounded" />;
  }
  return null;
}

/**
 * NPC: цвет по тегам (враг, мёртв), своя иконка или значок типа.
 * Один источник для сцены, каталога и экранов правил — квадрат везде одинаковый.
 */
export function npcLook(
  npc: { name?: string | null; tags?: string[] | null; icon_url?: string | null; img_url?: string | null },
  opts: Opts = {},
): EntityLook {
  const tags = Array.isArray(npc?.tags) ? npc.tags : [];
  const { color, icon: Icon } = getNpcStyle(tags.includes('dead'), tags.includes('enemy'));
  const name = String(npc?.name ?? '');
  return {
    color,
    icon: picture(name, npc?.img_url, npc?.icon_url, opts) ?? <Icon className="w-6 h-6" />,
  };
}

/** Светлая ли заливка: на ней белый значок не виден. */
export function isLightColor(color?: string | null): boolean {
  const m = String(color ?? '').trim().match(/^#?([0-9a-f]{3}|[0-9a-f]{6})$/i);
  if (!m) return false;
  const hex = m[1].length === 3 ? m[1].split('').map((c) => c + c).join('') : m[1];
  const [r, g, b] = [0, 2, 4].map((i) => parseInt(hex.slice(i, i + 2), 16) / 255);
  return 0.2126 * r + 0.7152 * g + 0.0722 * b > 0.7;
}

/** Персонаж: заливка цветом игрока, синий «персонажный» орнамент; без игрока — синий квадрат. */
export function characterLook(
  character: { name?: string | null; icon_url?: string | null; img_url?: string | null },
  playerColor?: string | null,
  opts: Opts = {},
): EntityLook {
  const name = String(character?.name ?? '');
  return {
    color: playerColor || TYPE_COLORS.character,
    ornament: playerColor ? TYPE_COLORS.character : undefined,
    icon:
      picture(name, character?.img_url, character?.icon_url, opts) ?? (
        <TYPE_ICONS.character color={isLightColor(playerColor) ? '#1f2937' : '#ffffff'} className="w-6 h-6" />
      ),
  };
}

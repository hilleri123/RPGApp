// Темы оформления стола: лобби, сессия, экран наблюдателя. Тема — только вид: палитра, орнаменты по
// углам, знаки на фоне и у контейнеров, базовые значки и цвета объектов. В сценарии хранится id темы;
// новая тема — новая запись в THEMES, на сервере менять ничего не нужно.

import {
  Anchor, Backpack, Bell, Bird, Bomb, Bot, Briefcase, Bug, Building, Building2, Cake, Candy, Castle, Cat, Cherry,
  Cog, Cpu, Drama, Droplets, Eye, Factory, FerrisWheel, Fingerprint, Fish, Flower2, Gem, Ghost, Gift, Glasses,
  HardHat, Heart, HeartCrack, IceCreamCone, Leaf, type LucideIcon, Mail, Moon, MoonStar, PartyPopper, PawPrint,
  Sailboat, Scroll, Shell, Snowflake, Sprout, Star, Sword, TreeDeciduous, TreePalm, TreePine, Trees, Turtle,
  WandSparkles, Wrench, Zap,
} from 'lucide-react';
import type { TypeColors, TypeIcons } from '@/lib/constants';
import { ornamentVars, type OrnamentName } from './ornaments';
import { paletteVars, type Tint } from './palette';

export interface TableTheme {
  id: string;
  name: string;
  hint: string;
  /** Праздники и времена года: в выборе они идут отдельной группой. */
  festive?: boolean;
  neutral: Tint;
  accent: Tint;
  /** Цвет орнаментов и рамок. */
  ink: string;
  ornament: OrnamentName;
  /** Базовые цвета и значки объектов: их видно, пока у объекта нет своей картинки. */
  colors: Partial<TypeColors>;
  icons: Partial<TypeIcons>;
}

export const DEFAULT_THEME = 'classic';

/** Все темы, кроме обычной: у неё ничего не меняется. */
export const THEMES: readonly TableTheme[] = [
  {
    id: 'steampunk',
    name: 'Стимпанк',
    hint: 'Латунь, медь, шестерёнки',
    neutral: { hue: 28, saturation: 0.3 },
    accent: { hue: 34, saturation: 0.72 },
    ink: '#d9a45b',
    ornament: 'gears',
    colors: { npc: '#4f9d84', enemy_npc: '#c2452d', dead_npc: '#57504a', item: '#b8763a', character: '#e0c36a', location: '#7a4a1c', obstacle: '#e08a1e' },
    icons: { npc: HardHat, enemy_npc: Bomb, item: Cog, character: Wrench, location: Factory },
  },
  {
    id: 'gothic',
    name: 'Готика',
    hint: 'Вампиры, склепы, багровый бархат',
    neutral: { hue: 345, saturation: 0.2 },
    accent: { hue: 350, saturation: 0.7 },
    ink: '#c98a94',
    ornament: 'tracery',
    colors: { npc: '#6f8f7a', enemy_npc: '#d11f3a', dead_npc: '#4d474f', item: '#8d5fb0', character: '#7d86c9', location: '#7a2140', obstacle: '#cf8a3a' },
    icons: { npc: Moon, enemy_npc: Droplets, item: Gem, character: Sword, location: Castle },
  },
  {
    id: 'forest',
    name: 'Дремучий лес',
    hint: 'Фэнтези, листва, старые тропы',
    neutral: { hue: 150, saturation: 0.22 },
    accent: { hue: 135, saturation: 0.5 },
    ink: '#93c58f',
    ornament: 'vines',
    colors: { npc: '#4fae6a', enemy_npc: '#d1492e', dead_npc: '#4f5750', item: '#a8783a', character: '#3f8fc4', location: '#5f7a1f', obstacle: '#d99a2b' },
    icons: { npc: Leaf, enemy_npc: PawPrint, item: Backpack, character: Sword, location: Trees },
  },
  {
    id: 'mythos',
    name: 'Зов глубин',
    hint: 'Космический ужас, море, щупальца',
    neutral: { hue: 184, saturation: 0.3 },
    accent: { hue: 172, saturation: 0.65 },
    ink: '#6fc3b4',
    ornament: 'tentacles',
    colors: { npc: '#45b08c', enemy_npc: '#d6405f', dead_npc: '#47545a', item: '#8a72c9', character: '#4a90d0', location: '#126a7d', obstacle: '#d2a03c' },
    icons: { npc: Shell, enemy_npc: Eye, item: Scroll, location: Anchor },
  },
  {
    id: 'neon',
    name: 'Неон',
    hint: 'Киберпанк, схемы, ночной город',
    neutral: { hue: 255, saturation: 0.32 },
    accent: { hue: 312, saturation: 0.8 },
    ink: '#e879f9',
    ornament: 'circuits',
    colors: { npc: '#19c39c', enemy_npc: '#ff3355', dead_npc: '#55506b', item: '#a855f7', character: '#22a7f0', location: '#3a24a0', obstacle: '#f5a30b' },
    icons: { npc: Bot, enemy_npc: Zap, item: Cpu, location: Building2 },
  },
  {
    id: 'noir',
    name: 'Нуар',
    hint: 'Детектив, ар-деко, дым и золото',
    neutral: { hue: 42, saturation: 0.07 },
    accent: { hue: 44, saturation: 0.6 },
    ink: '#d3b76b',
    ornament: 'deco',
    colors: { npc: '#6fa07f', enemy_npc: '#c43c3c', dead_npc: '#55534f', item: '#9a7bb0', character: '#5f8fbf', location: '#7a5f1c', obstacle: '#d6992f' },
    icons: { npc: Glasses, enemy_npc: Fingerprint, item: Briefcase, location: Building },
  },
  {
    id: 'newyear',
    name: 'Новый год',
    hint: 'Ёлка, снег, золотые шары',
    festive: true,
    neutral: { hue: 212, saturation: 0.36 },
    accent: { hue: 152, saturation: 0.62 },
    ink: '#f2d58a',
    ornament: 'fir',
    colors: { npc: '#3fae6b', enemy_npc: '#d62f3f', dead_npc: '#505a66', item: '#e0b23c', character: '#4aa3e0', location: '#1f5c4a', obstacle: '#e07a2e' },
    icons: { npc: Bell, enemy_npc: Snowflake, item: Gift, character: Star, location: TreePine },
  },
  {
    id: 'summer',
    name: 'Лето',
    hint: 'Море, солнце, каникулы',
    festive: true,
    neutral: { hue: 197, saturation: 0.42 },
    accent: { hue: 16, saturation: 0.82 },
    ink: '#ffd166',
    ornament: 'seaside',
    colors: { npc: '#3dbf8a', enemy_npc: '#e0435a', dead_npc: '#53606a', item: '#f0785a', character: '#3aa0e8', location: '#0f7a86', obstacle: '#f2b632' },
    icons: { npc: Turtle, enemy_npc: Fish, item: IceCreamCone, character: Sailboat, location: TreePalm },
  },
  {
    id: 'halloween',
    name: 'Хэллоуин',
    hint: 'Тыквы, паутина, призраки',
    festive: true,
    neutral: { hue: 272, saturation: 0.26 },
    accent: { hue: 24, saturation: 0.9 },
    ink: '#ff9f45',
    ornament: 'cobweb',
    colors: { npc: '#7fb04a', enemy_npc: '#d9304a', dead_npc: '#565060', item: '#a066d6', character: '#5b8fe0', location: '#4a2c78', obstacle: '#f08a24' },
    icons: { npc: Cat, enemy_npc: Ghost, item: Candy, character: WandSparkles, location: MoonStar },
  },
  {
    id: 'valentine',
    name: 'День влюблённых',
    hint: 'Сердца, письма, розовый вечер',
    festive: true,
    neutral: { hue: 320, saturation: 0.22 },
    accent: { hue: 333, saturation: 0.82 },
    ink: '#ffb3cf',
    ornament: 'hearts',
    colors: { npc: '#5fb08a', enemy_npc: '#c4243f', dead_npc: '#5d525a', item: '#e0a04a', character: '#f0709f', location: '#8a2f6b', obstacle: '#e8743c' },
    icons: { npc: Bird, enemy_npc: HeartCrack, item: Mail, character: Heart, location: Flower2 },
  },
  {
    id: 'spring',
    name: '8 Марта',
    hint: 'Весна, цветы, первая зелень',
    festive: true,
    neutral: { hue: 112, saturation: 0.17 },
    accent: { hue: 84, saturation: 0.62 },
    ink: '#ffc2dc',
    ornament: 'blossom',
    colors: { npc: '#6cc04a', enemy_npc: '#d64545', dead_npc: '#565e54', item: '#e58ab8', character: '#5aa6e0', location: '#2f7a4f', obstacle: '#ecc23a' },
    icons: { npc: Bird, enemy_npc: Bug, item: Cherry, character: Flower2, location: TreeDeciduous, obstacle: Sprout },
  },
  {
    id: 'party',
    name: 'День рождения',
    hint: 'Флажки, салют, торт — на любой праздник',
    festive: true,
    neutral: { hue: 236, saturation: 0.3 },
    accent: { hue: 190, saturation: 0.85 },
    ink: '#ffd75e',
    ornament: 'fireworks',
    colors: { npc: '#35c08f', enemy_npc: '#f0405e', dead_npc: '#565a70', item: '#b06af0', character: '#3fa9f5', location: '#2f3f9e', obstacle: '#f7a02c' },
    icons: { npc: PartyPopper, enemy_npc: Drama, item: Gift, character: Cake, location: FerrisWheel },
  },
];

export function findTheme(id?: string | null): TableTheme | null {
  return THEMES.find((t) => t.id === id) ?? null;
}

const ready = new Map<string, Record<string, string>>();

/** CSS-переменные темы; считаются один раз. */
export function themeVars(theme: TableTheme): Record<string, string> {
  let vars = ready.get(theme.id);
  if (!vars) {
    vars = { ...paletteVars(theme.neutral, theme.accent), ...ornamentVars(theme.ornament, theme.ink), '--theme-ink': theme.ink };
    ready.set(theme.id, vars);
  }
  return vars;
}

export type { LucideIcon };

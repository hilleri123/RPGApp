export type EntityRef = {
  id: string;
  name: string;
  data: Record<string, any>;
};

/** Персонаж, каким он приходит вместе с ходом. */
export type SceneCharacterRef = EntityRef & {
  containers?: Array<{ id: string; items?: EntityRef[] }>;
};

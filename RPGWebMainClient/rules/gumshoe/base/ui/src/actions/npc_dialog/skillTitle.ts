/** Название навыка из книги правил, которую ход несёт с собой. */
export const skillTitle = (action: any, id: string): string =>
  (action?.workflow?.context?.skills?.skills ?? []).find((s: any) => s.id === id)?.title ?? id;

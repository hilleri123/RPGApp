/** Снимок видимой части страницы. Узлы с data-no-capture и перечисленные id в него не попадают. */
export async function captureViewport(skipIds: string[] = []): Promise<string | null> {
  try {
    const { domToPng } = await import('modern-screenshot');
    return await domToPng(document.documentElement, {
      width: window.innerWidth,
      height: window.innerHeight,
      scale: Math.min(window.devicePixelRatio || 1, 2),
      filter: (node) =>
        !(node instanceof HTMLElement && (skipIds.includes(node.id) || node.dataset.noCapture !== undefined)),
    });
  } catch (err) {
    console.warn('снимок экрана не получился', err);
    return null;
  }
}

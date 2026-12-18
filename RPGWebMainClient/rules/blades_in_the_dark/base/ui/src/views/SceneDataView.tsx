'use client';

import { modeTitle } from '../editors/SceneDataEditor';

export default function SceneDataView({ data }: { data?: Record<string, any> | null }) {
  return <div className="text-sm text-white/90">{modeTitle(data?.mode)}</div>;
}

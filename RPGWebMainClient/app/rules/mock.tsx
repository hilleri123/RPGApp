import { ActionHandlerProps } from "./types";

/** Поля правил, для которых у системы нет своего экрана. Пустые показывать незачем. */
export function RulesDataViewer({ data }: { data: any }) {
  const filled = Object.keys(data ?? {}).some((key) => key !== 'rule_id_str' && !key.startsWith('_'));
  if (!filled) return null;
  return (
    <pre className="text-xs bg-black/30 border border-gray-700 rounded-md p-2 overflow-x-auto">
      {JSON.stringify(data ?? {}, null, 2)}
    </pre>
  );
}

export function RulesDataEditorStub({
  data,
  onChange,
}: {
  data: any;
  onChange?: (next: any) => void;
}) {
  return (
    <div className="space-y-2">
      <div className="text-xs text-gray-400">
        У этих правил нет такого редактора.
      </div>
      <RulesDataViewer data={data} />
    </div>
  );
}


export const RulesActionHandlerStub: React.FC<ActionHandlerProps> = ({ action, value }) => {
  return (
    <div className="space-y-2">
      <div className="text-xs text-gray-400">
        Экран этого хода не найден.
      </div>
      <pre className="text-xs bg-black/30 border border-gray-700 rounded-md p-2 overflow-x-auto">
        {JSON.stringify({ action, value }, null, 2)}
      </pre>
    </div>
  );
};
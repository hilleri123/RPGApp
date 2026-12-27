
import { ThemeButton } from '@/app/components/theme/ThemePicker';
import { SessionFeedsTabs } from "../common/SessionFeedsTabs";

interface PlayerLogTabProps {
  sessionId: string;
}

export default function PlayerLogTab({ sessionId }: PlayerLogTabProps) {
  return (
    <div className="flex flex-col min-h-0 h-full px-1">
      <div className="mb-2 flex shrink-0 items-center justify-between">
        <h2 className="font-semibold text-sm text-white">История</h2>
        <ThemeButton compact className="h-8 w-8" />
      </div>
      <div className="flex-1 min-h-0">
        <SessionFeedsTabs sessionId={sessionId} fillAvailable />
      </div>
    </div>
  );
}

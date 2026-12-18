from __future__ import annotations

from typing import Any, Optional
from uuid import UUID

from app.scheme.session.log import LogActionText, LogMsgBase, LogRoll
from app.logger import logger


def log_event_draft_to_model(user_id: UUID, draft: dict[str, Any]) -> Optional[LogMsgBase]:
    if not isinstance(draft, dict):
        return None

    log_type = draft.get("log_type")
    payload = {k: v for k, v in draft.items() if k != "log_type"}
    payload["user_id"] = user_id

    if log_type == "action_text":
        return LogActionText.model_validate(payload)
    if log_type == "roll":
        return LogRoll.model_validate(payload)

    logger.warning("unknown log_event draft type=%s", log_type)
    return None


def extract_workflow_log_lines(workflow: Optional[dict[str, Any]]) -> list[str]:
    if not isinstance(workflow, dict):
        return []
    context = workflow.get("context") or {}
    entry = context.get("entry") or {}
    lines = entry.get("log_lines") or []
    if not isinstance(lines, list):
        return []
    return [str(x) for x in lines if str(x).strip()]

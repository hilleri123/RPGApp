"""Описание полей карточки: отпечаток для кэша и чистый лист у старых правил."""

from app.routes.rules.schema_helpers import compute_schema_etag
from plugins.common.protocols.editor_dispatch import manager_init


def test_etag_follows_the_schema():
    etag = compute_schema_etag({"a": 1, "b": 2})
    assert etag == compute_schema_etag({"b": 2, "a": 1}) and etag.startswith('"')
    assert etag != compute_schema_etag({"a": 1, "b": 3})


def test_init_fallback_from_config_initial_data():
    class _Mgr:
        def config(self, context=None):
            return {"fields": [], "initialData": {"type": "clue", "name": ""}}

    assert manager_init(_Mgr(), {}) == {"type": "clue", "name": ""}


def test_init_empty_when_manager_has_no_init_or_initial_data():
    class _Mgr:
        def config(self, context=None):
            return {}

    assert manager_init(_Mgr(), {}) == {}

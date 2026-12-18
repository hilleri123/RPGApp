"""Описание полей карточки: отпечаток для кэша."""

from app.routes.rules.schema_helpers import compute_schema_etag


def test_etag_follows_the_schema():
    etag = compute_schema_etag({"a": 1, "b": 2})
    assert etag == compute_schema_etag({"b": 2, "a": 1}) and etag.startswith('"')
    assert etag != compute_schema_etag({"a": 1, "b": 3})

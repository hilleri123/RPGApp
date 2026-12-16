"""Картинка из запроса → наш диск. Тип определяется по содержимому, а не по имени файла."""

from __future__ import annotations

import io

from fastapi import HTTPException, UploadFile

from app.infrastructure import s3_service

MAX_IMAGE = 15 * 1024 * 1024
TYPES = {"PNG": ".png", "JPEG": ".jpg", "WEBP": ".webp", "GIF": ".gif"}


async def save_picture(file: UploadFile, folder: str, name: str) -> str:
    from PIL import Image

    raw = await file.read(MAX_IMAGE + 1)
    if len(raw) > MAX_IMAGE:
        raise HTTPException(413, "Картинка больше 15 МБ")
    try:
        with Image.open(io.BytesIO(raw)) as picture:
            suffix = TYPES.get(picture.format or "")
    except Exception:
        suffix = None
    if suffix is None:
        raise HTTPException(415, "Нужна картинка PNG, JPEG, WebP или GIF")
    return await s3_service.upload_file(UploadFile(io.BytesIO(raw), filename=f"image{suffix}"), folder, name)

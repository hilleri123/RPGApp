from typing import Optional
from pydantic import BaseModel, EmailStr, HttpUrl
from uuid import UUID


class UserBase(BaseModel):
    email: Optional[EmailStr] = None
    full_name: Optional[str] = None

class UserCreate(UserBase):
    password: str


class User(UserBase):
    id: UUID
    is_admin: bool = False
    can_be_master: bool = False
    is_active: bool = True
    telegram_id: Optional[int] = None

    icon_url: Optional[HttpUrl] = None
    img_url: Optional[HttpUrl] = None

    class Config:
        from_attributes = True 

class UserUpdate(User):
    """Админская правка пользователя: сюда входят и роли."""
    id: Optional[UUID] = None
    new_password: Optional[str] = None
    old_password: Optional[str] = None


class UserSelfUpdate(BaseModel):
    """Правка собственного профиля. Роли и id недоступны намеренно:
    поля этой схемы присваиваются объекту пользователя без дополнительной фильтрации."""
    email: Optional[EmailStr] = None
    full_name: Optional[str] = None
    icon_url: Optional[HttpUrl] = None
    img_url: Optional[HttpUrl] = None
    new_password: Optional[str] = None
    old_password: Optional[str] = None


class WebAppData(BaseModel):
    """Подписанная строка, с которой Telegram открывает мини-приложение."""
    initData: str


class LinkAuthIn(BaseModel):
    token: str


class SignedIn(BaseModel):
    """Ответ на вход. Токены уходят только в httpOnly-куках: скрипту страницы они не нужны."""
    user: User

from fastapi import APIRouter

from app.rules import systems

router = APIRouter(prefix="/rulesystems", tags=["rulesystems"])


@router.get("")
def list_rulesystems():
    return systems.listing()

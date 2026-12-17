"""Чужую строку урона, пока её не бросили, видят только мастер, автор и бросающий."""

from app.services.damage_roll_visibility import hide_unrolled_damage

CHANGES = "perform_move.change_manifest"


def seen(user: str, **payload) -> int:
    line = {"kind": "damage", "payload": {"roller_user_id": "player", "declared_by": "author", **payload}}
    action = {"actionKey": "perform_move", "workflow": {"stageData": {"stages": {CHANGES: {"lines": [line]}}}}}
    hide_unrolled_damage(action, user)
    return len(action["workflow"]["stageData"]["stages"][CHANGES]["lines"])


def test_unrelated_player_does_not_see_damage_before_the_roll():
    assert [seen(user) for user in ("player", "author", "other")] == [1, 1, 0]
    assert seen("other", rolled=True) == 1

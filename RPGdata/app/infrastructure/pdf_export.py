from jinja2 import Environment, FileSystemLoader
from weasyprint import HTML
from io import BytesIO
from uuid import UUID
from app import models, scheme
from sqlalchemy.ext.asyncio import AsyncSession
from sqlalchemy import select
from sqlalchemy.orm import selectinload
from datetime import datetime
from app.crud import crud_stmt_scenario
from app.rules import systems


def make_pdf(html: str) -> bytes:
    return HTML(string=html, base_url=".").write_pdf()


class _Cards:
    """Карточки сценария. Их вид в PDF знают правила: спрашиваем обо всех разом, когда собрали список."""

    def __init__(self) -> None:
        self._asked: list[tuple[str, dict]] = []

    def all(self, entity: str, objects, **extra) -> list[dict]:
        rows = [{entity: obj, "data_html": None, **extra} for obj in objects or []]
        self._asked += [(entity, row) for row in rows]
        return rows

    async def fill(self, system: str | None) -> None:
        blocks = await systems.printed(system, [(entity, row[entity].data or {}) for entity, row in self._asked])
        for (_, row), block in zip(self._asked, blocks):
            row["data_html"] = block or None


class ScenarioPDFExporter:
    def __init__(self, template_dir: str = "templates/pdf"):
        self.env = Environment(loader=FileSystemLoader(template_dir))

        def flatten(seq):
            for sub in seq:
                if not sub:
                    continue
                for x in sub:
                    yield x
        self.env.filters['flatten'] = flatten

    async def export_scenario(
        self,
        db: AsyncSession,
        scenario_id: UUID,
        include_master_only: bool = True,
    ) -> BytesIO:
        scenario = await self._load_scenario(db, scenario_id)
        locations_tree = self._number_items(self._build_locations_hierarchy(scenario.locations))
        cards = _Cards()

        def exposures(scene_exposures):
            return [{
                "exposure": se,
                "exp_npcs": cards.all("npc", se.npcs) + cards.all("npc", se.template_npcs, is_template=True),
                "exp_items": cards.all("item", se.items) + cards.all("item", se.template_items, is_template=True),
                "exp_obstacles": cards.all("obstacle", se.obstacles),
            } for se in scene_exposures or []]

        def locations(nodes: list[dict]) -> list[dict]:
            return [{
                "number": node["number"],
                "location": node["location"],
                "exposures": exposures(node["location"].scene_exposures),
                "children": locations(node["children"]),
            } for node in nodes]

        context = {
            "scenario": scenario,
            "locations_tree": locations(locations_tree),
            "characters": cards.all("character", scenario.characters),
            "npcs": cards.all("npc", scenario.npcs),
            "items": cards.all("item", scenario.items),
            "story_beats": [{
                "beat": beat,
                "beat_npcs": cards.all("npc", beat.npcs),
                "exposures": exposures(beat.scene_exposures),
            } for beat in scenario.story_beats or []],
            "include_master_only": include_master_only,
            "generated_at": datetime.now().isoformat(),
        }

        await cards.fill(scenario.rule_id_str)

        template = self.env.get_template("scenario.html")
        html_content = template.render(context)
        pdf_bytes = HTML(string=html_content, base_url=".").write_pdf()
        return BytesIO(pdf_bytes)

    async def _load_scenario(self, db: AsyncSession, scenario_id: UUID):
        result = await db.execute(
            crud_stmt_scenario()
            .options(
                selectinload(models.Scenario.locations)
                    .selectinload(models.Location.scene_exposures)
                    .options(
                        selectinload(models.SceneExposure.npcs),
                        selectinload(models.SceneExposure.items),
                        selectinload(models.SceneExposure.obstacles),
                        selectinload(models.SceneExposure.template_npc_links)
                            .selectinload(models.SceneExposureTemplateNPC.template_npc),
                        selectinload(models.SceneExposure.template_item_links)
                            .selectinload(models.SceneExposureTemplateItem.template_item),
                    ),

                selectinload(models.Scenario.story_beats)
                    .options(
                        selectinload(models.StoryBeat.npcs),
                        selectinload(models.StoryBeat.scene_exposures)
                            .options(
                                selectinload(models.SceneExposure.npcs),
                                selectinload(models.SceneExposure.items),
                                selectinload(models.SceneExposure.obstacles),
                                selectinload(models.SceneExposure.template_npc_links)
                                    .selectinload(models.SceneExposureTemplateNPC.template_npc),
                                selectinload(models.SceneExposure.template_item_links)
                                    .selectinload(models.SceneExposureTemplateItem.template_item),
                            ),
                    ),

                # NPC сценария
                selectinload(models.Scenario.npcs),

                # предметы сценария
                selectinload(models.Scenario.items),

                # персонажи + их предметы
                selectinload(models.Scenario.characters)
                    .selectinload(models.PlayerCharacter.owned_item_links),

                # заметки, счётчики
                selectinload(models.Scenario.notes),
                selectinload(models.Scenario.counters),

                # автор
                selectinload(models.Scenario.user),
            )
            .where(models.Scenario.id == scenario_id)
        )
        scenario = result.scalars().first()
        if not scenario:
            raise ValueError(f"Scenario {scenario_id} not found")
        return scenario

    def _build_locations_hierarchy(self, locations: list) -> list[dict]:
        nodes = {loc.id: {"location": loc, "children": []} for loc in locations}
        roots: list[dict] = []
        for loc in locations:
            node = nodes[loc.id]
            if loc.parent_location_id is None:
                roots.append(node)
            else:
                parent = nodes.get(loc.parent_location_id)
                if parent:
                    parent["children"].append(node)
                else:
                    roots.append(node)
        return roots

    def _number_items(self, roots: list[dict], prefix: str = "") -> list[dict]:
        numbered = []
        for idx, node in enumerate(roots, 1):
            number = f"{prefix}{idx}" if prefix else str(idx)
            numbered.append({
                "number": number,
                "location": node["location"],
                "children": self._number_items(node["children"], f"{number}."),
            })
        return numbered

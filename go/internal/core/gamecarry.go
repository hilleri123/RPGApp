package core

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Перенос между шагами кампании — apply_carryover_after_clone (app/services/campaign_carryover.py):
// предметы персонажей игроков, NPC и предметы прошлого шага приезжают в новую копию.

type carriedThing struct {
	ID                    *string         `json:"id"`
	Name                  *string         `json:"name"`
	DescriptionForPlayers *string         `json:"description_for_players"`
	DescriptionForMaster  *string         `json:"description_for_master"`
	IconURL               *string         `json:"icon_url"`
	ImgURL                *string         `json:"img_url"`
	Tags                  json.RawMessage `json:"tags"`
	Data                  json.RawMessage `json:"data"`
	QuestHTMLMark         *string         `json:"quest_html_mark"`
	OwnedItems            json.RawMessage `json:"owned_items"`
	Containers            json.RawMessage `json:"containers"`
	Qty                   json.RawMessage `json:"qty"`
	Equipped              json.RawMessage `json:"equipped"`
}

type carriedContainer struct {
	Name      *string         `json:"name"`
	Data      json.RawMessage `json:"data"`
	IsDefault json.RawMessage `json:"is_default"`
	Items     []carriedThing  `json:"items"`
}

// rawTruthy — значение JSON истинно по правилам Python.
func rawTruthy(raw json.RawMessage) bool {
	var v any
	return len(raw) > 0 && json.Unmarshal(raw, &v) == nil && anyTruthy(v)
}

func orName(name *string, fallback string) string {
	if name == nil || *name == "" {
		return fallback
	}
	return *name
}

// carryStamp — stamp_entity_data(data or {}, rule or rule_id_str из самих данных). У Python пометку прошлого шага
// перебивали правила нового, и чужие поля оставались; такие карточки переводит adoptForeign.
func carryStamp(raw json.RawMessage, rule *string) string {
	var data ordered
	if rawTruthy(raw) {
		text := string(raw)
		data = parseOrdered(&text)
	}
	stamp := ""
	if rule != nil {
		stamp = *rule
	}
	var own string
	if json.Unmarshal(data.get("rule_id_str"), &own) == nil && (stamp == "" || foreignMark(own, stamp)) {
		stamp = strings.TrimSpace(own)
	}
	if stamp != "" {
		v, _ := json.Marshal(stamp)
		data = data.with("rule_id_str", v)
	}
	out, _ := json.Marshal(data)
	return string(out)
}

func carriedTags(raw json.RawMessage) []string {
	var tags []string
	if rawTruthy(raw) {
		_ = json.Unmarshal(raw, &tags)
	}
	if tags == nil {
		tags = []string{}
	}
	return tags
}

func (s *Server) carryOver(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, raw json.RawMessage) error {
	var co struct {
		Characters map[string]carriedThing `json:"characters_by_user"`
		NPCs       []carriedThing          `json:"npcs"`
		Items      []carriedThing          `json:"items"`
	}
	if err := json.Unmarshal(raw, &co); err != nil {
		return nil // перенос не читается — копия едет без него
	}
	var rule *string
	if err := tx.QueryRow(ctx, `SELECT rule_id_str FROM scenario WHERE id = $1`, scenario).Scan(&rule); err != nil {
		return err
	}
	for _, ch := range co.Characters {
		if ch.ID == nil || *ch.ID == "" {
			continue
		}
		old, err := uuid.Parse(*ch.ID)
		if err != nil {
			continue
		}
		hero := old
		_ = tx.QueryRow(ctx, `SELECT new FROM clone_map WHERE old = $1`, old).Scan(&hero)
		var data struct {
			Owned      json.RawMessage `json:"_campaign_owned_items"`
			Containers json.RawMessage `json:"_campaign_containers"`
		}
		if rawTruthy(ch.Data) {
			_ = json.Unmarshal(ch.Data, &data)
		}
		owned := ch.OwnedItems
		if !rawTruthy(owned) {
			owned = data.Owned
		}
		containers := ch.Containers
		if !rawTruthy(containers) {
			containers = data.Containers
		}
		if err := s.carryOwned(ctx, tx, scenario, "character_id", hero, owned, containers, rule); err != nil {
			return err
		}
	}
	for _, npc := range co.NPCs {
		id := uuid.New()
		tags := carriedTags(npc.Tags)
		if _, err := tx.Exec(ctx, `INSERT INTO npc (id, name, description_for_players, description_for_master, icon_url, img_url,
				tags, data, scenario_id) VALUES ($1, $2, $3, $4, $5, $6, $7::json, $8::json, $9)`,
			id, orName(npc.Name, "NPC"), npc.DescriptionForPlayers, npc.DescriptionForMaster, npc.IconURL, npc.ImgURL,
			jsonText(tags), carryStamp(npc.Data, rule), scenario); err != nil {
			return err
		}
		if err := FrontTags(ctx, tx, scenario, FrontNPC, id, nil, tags); err != nil {
			return err
		}
		if err := s.carryOwned(ctx, tx, scenario, "npc_id", id, npc.OwnedItems, npc.Containers, rule); err != nil {
			return err
		}
	}
	for _, it := range co.Items {
		if _, err := carryItem(ctx, tx, scenario, it, rule); err != nil {
			return err
		}
	}
	return nil
}

// carryItem — _create_item_from_dump.
func carryItem(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, it carriedThing, rule *string) (uuid.UUID, error) {
	id := uuid.New()
	tags := carriedTags(it.Tags)
	if _, err := tx.Exec(ctx, `INSERT INTO game_item (id, name, description_for_players, description_for_master, icon_url,
			img_url, tags, data, quest_html_mark, scenario_id) VALUES ($1, $2, $3, $4, $5, $6, $7::json, $8::json, $9, $10)`,
		id, orName(it.Name, "Предмет"), it.DescriptionForPlayers, it.DescriptionForMaster, it.IconURL, it.ImgURL,
		jsonText(tags), carryStamp(it.Data, rule), it.QuestHTMLMark, scenario); err != nil {
		return id, err
	}
	return id, FrontTags(ctx, tx, scenario, FrontItem, id, nil, tags)
}

func carriedQty(it carriedThing) *int {
	var n int
	if json.Unmarshal(it.Qty, &n) != nil || n == 0 {
		n = 1
	}
	return &n
}

func carriedEquipped(it carriedThing) *bool {
	worn := rawTruthy(it.Equipped)
	return &worn
}

// carryOwned — _attach_owned_items: контейнеры владельца с их предметами или плоский список в основной.
func (s *Server) carryOwned(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, column string, owner uuid.UUID,
	owned, containers json.RawMessage, rule *string) error {
	if rawTruthy(containers) {
		var list []carriedContainer
		if err := json.Unmarshal(containers, &list); err != nil {
			return nil
		}
		for _, c := range list {
			data := "{}"
			if rawTruthy(c.Data) {
				data = string(c.Data)
			}
			target, err := defaultContainer(ctx, tx, &scenario, column, owner)
			if err != nil {
				return err
			}
			if rawTruthy(c.IsDefault) {
				if c.Name != nil && *c.Name != "" {
					if _, err := tx.Exec(ctx, `UPDATE inventory SET name = $2 WHERE id = $1`, target, *c.Name); err != nil {
						return err
					}
				}
				if _, err := tx.Exec(ctx, `UPDATE inventory SET data = $2::json WHERE id = $1`, target, data); err != nil {
					return err
				}
			} else {
				name := strings.TrimSpace(orName(c.Name, "Контейнер"))
				if name == "" {
					name = "Контейнер"
				}
				target = uuid.New()
				if _, err := tx.Exec(ctx, `INSERT INTO inventory (id, scenario_id, name, membership_token, version, changed_at, `+column+`,
					data, open_to_players, is_default, sort_order) VALUES ($1, $2, $3, $4, 1, now(), $5, $6::json, false, false, 0)`,
					target, scenario, name, uuid.New(), owner, data); err != nil {
					return err
				}
			}
			for _, it := range c.Items {
				item, err := carryItem(ctx, tx, scenario, it, rule)
				if err != nil {
					return err
				}
				if _, err := placeItem(ctx, tx, item, target, carriedQty(it), carriedEquipped(it)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	var list []carriedThing
	if rawTruthy(owned) {
		_ = json.Unmarshal(owned, &list)
	}
	for _, it := range list {
		item, err := carryItem(ctx, tx, scenario, it, rule)
		if err != nil {
			return err
		}
		target, err := defaultContainer(ctx, tx, &scenario, column, owner)
		if err != nil {
			return err
		}
		if _, err := placeItem(ctx, tx, item, target, carriedQty(it), carriedEquipped(it)); err != nil {
			return err
		}
	}
	return nil
}

package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Шаблоны набора — /template_sets/{id}/npcs|items|characters (app/routes/template_sets).
//
// Шаблон — объект без сценария с тегом template, входящий в набор (entity_pack_member).
// Как у Python: права на набор не проверяются (нужна только роль мастера), вещи шаблона
// держатся прежним владением (item_ownership), а не контейнерами.

const templateTag = "template"

// templateKind — что отличает шаблоны НПС, предметов и персонажей.
type templateKind struct {
	path     string // npcs, items, characters
	param    string // имя id в пути, как у Python
	member   string // entity_kind в составе набора
	entity   string // карточка для правил
	key      string // ключ объекта в ответе
	folder   string // папка картинок
	owner    string // колонка владельца в item_ownership
	owned    string // поле со списком вещей в карточке
	notFound string
}

var templateKinds = []templateKind{
	{path: "npcs", param: "npc_id", member: "npc", entity: "npc", key: "npc", folder: "npc", owner: "npc_id", owned: "owned_items",
		notFound: "NPC template не найден"},
	{path: "items", param: "item_id", member: "game_item", entity: "item", key: "item", folder: "item", owner: "owner_item_id",
		owned: "contained_items", notFound: "Item template not found"},
	{path: "characters", param: "character_id", member: "player_character", entity: "character", key: "character", folder: "character",
		owner: "character_id", owned: "owned_items", notFound: "Character template не найден"},
}

// scope — условие «шаблон этого набора»; набор — параметр $n.
func (k templateKind) scope(n int) string {
	alone := "scenario_id IS NULL"
	if k.member == "player_character" {
		alone = "NOT EXISTS (SELECT 1 FROM character_scenario WHERE character_id = player_character.id)"
	}
	return alone + ` AND id IN (SELECT entity_id FROM entity_pack_member WHERE pack_id = $` + fmt.Sprint(n) + ` AND entity_kind = '` + k.member + `')`
}

func (k templateKind) table() string {
	switch k.member {
	case "game_item":
		return "game_item"
	case "player_character":
		return "player_character"
	}
	return "npc"
}

func (k templateKind) load(ctx context.Context, s *Server, q querier, pack, id uuid.UUID) (any, error) {
	nf := failure{status: http.StatusNotFound, detail: k.notFound}
	switch k.member {
	case "game_item":
		return s.itemIn(ctx, q, k.scope(2), pack, id, nf)
	case "player_character":
		return s.characterIn(ctx, q, k.scope(2), pack, id, nf)
	}
	return s.npcIn(ctx, q, k.scope(2), pack, id, nf)
}

var packNotFound = failure{status: http.StatusNotFound, detail: "Entity pack not found"}

// pack — набор из пути: его правила.
func (s *Server) pack(ctx context.Context, r *http.Request) (uuid.UUID, Scenario, error) {
	id, err := PathID(r, "template_set_id")
	if err != nil {
		return id, Scenario{}, err
	}
	var rule string
	err = s.DB.QueryRow(ctx, `SELECT rule_id_str FROM entity_pack WHERE id = $1`, id).Scan(&rule)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, Scenario{}, packNotFound
	}
	// Проверке карточек нужны только правила: у шаблона они от набора.
	return id, Scenario{RuleID: &rule}, err
}

func (s *Server) templateRoutes(mux *http.ServeMux) {
	for _, k := range templateKinds {
		base := "/template_sets/{template_set_id}/" + k.path
		mux.HandleFunc("POST "+base+"/validate", s.templateValidate(k))
		mux.HandleFunc("GET "+base, s.templateList(k))
		mux.HandleFunc("GET "+base+"/{"+k.param+"}", s.templateGet(k))
		mux.HandleFunc("POST "+base, s.templateSave(k, false))
		mux.HandleFunc("PUT "+base+"/{"+k.param+"}", s.templateSave(k, true))
		mux.HandleFunc("DELETE "+base+"/{"+k.param+"}", s.templateDelete(k))
	}
}

func (s *Server) templateValidate(k templateKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.master(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		ctx := r.Context()
		_, rules, err := s.pack(ctx, r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		b, err := ReadBody(r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		in := readTemplate(k, b)
		if err := b.Err(); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		res, err := s.check(ctx, rules, k.entity, in.cardFields)
		s.answer(w, r, res, err)
	}
}

func (s *Server) templateList(k templateKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.master(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		ctx := r.Context()
		pack, _, err := s.pack(ctx, r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		q := &query{r: r}
		skip, limit := q.Int("skip", 0), q.Int("limit", 100)
		if err := q.Err(); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		var out any
		switch k.member {
		case "npc":
			out, err = s.templateNPCs(ctx, k, pack, skip, limit)
		case "game_item":
			out, err = s.templateItems(ctx, k, pack, skip, limit)
		default:
			out, err = s.templateCharacters(ctx, k, pack, skip, limit)
		}
		s.answer(w, r, out, err)
	}
}

func (s *Server) templateNPCs(ctx context.Context, k templateKind, pack uuid.UUID, skip, limit int) ([]npcListItem, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, name, tags, description_for_master, description_for_players, icon_url, img_url
		FROM npc WHERE `+k.scope(1)+` ORDER BY name OFFSET $2 LIMIT $3`, pack, skip, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (npcListItem, error) {
		var n npcListItem
		err := r.Scan(&n.ID, &n.Name, &n.Tags, &n.DescriptionForMaster, &n.DescriptionForPlayers, &n.IconURL, &n.ImgURL)
		n.IconURL, n.ImgURL = httpURL(n.IconURL), httpURL(n.ImgURL)
		n.ExposureNames = []string{} // сцены шаблона Python в списке не загружает
		return n, err
	})
	return orEmpty(out), err
}

type itemListItem struct {
	Name                  string    `json:"name"`
	Tags                  []string  `json:"tags"`
	DescriptionForMaster  *string   `json:"description_for_master"`
	DescriptionForPlayers *string   `json:"description_for_players"`
	IconURL               *string   `json:"icon_url"`
	ImgURL                *string   `json:"img_url"`
	QuestHTMLMark         *string   `json:"quest_html_mark"`
	ID                    uuid.UUID `json:"id"`
}

func (s *Server) templateItems(ctx context.Context, k templateKind, pack uuid.UUID, skip, limit int) ([]itemListItem, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+itemColumns+` FROM game_item WHERE `+k.scope(1)+` ORDER BY name OFFSET $2 LIMIT $3`,
		pack, skip, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (itemListItem, error) {
		it, err := scanItem(r)
		return itemListItem{Name: it.Name, Tags: it.Tags, DescriptionForMaster: it.DescriptionForMaster,
			DescriptionForPlayers: it.DescriptionForPlayers, IconURL: it.IconURL, ImgURL: it.ImgURL,
			QuestHTMLMark: it.QuestHTMLMark, ID: it.ID}, err
	})
	return orEmpty(out), err
}

func (s *Server) templateCharacters(ctx context.Context, k templateKind, pack uuid.UUID, skip, limit int) ([]characterListItem, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, name, short_desc, story, icon_url, img_url, tags, location_id, bound_user_id
		FROM player_character WHERE `+k.scope(1)+` ORDER BY name OFFSET $2 LIMIT $3`, pack, skip, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (characterListItem, error) {
		var c characterListItem
		err := r.Scan(&c.ID, &c.Name, &c.ShortDesc, &c.Story, &c.IconURL, &c.ImgURL, &c.Tags, &c.LocationID, &c.BoundUserID)
		c.IconURL, c.ImgURL = httpURL(c.IconURL), httpURL(c.ImgURL)
		return c, err
	})
	return orEmpty(out), err
}

func (s *Server) templateGet(k templateKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.master(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		ctx := r.Context()
		pack, _, err := s.pack(ctx, r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		id, err := PathID(r, k.param)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		out, err := k.load(ctx, s, s.DB, pack, id)
		s.answer(w, r, out, err)
	}
}

type templateInput struct {
	cardFields
	shortDesc, story, quest *string
	bound                   *uuid.UUID
	owned                   []ownedLink
	form                    cardForm
}

func readTemplate(k templateKind, b *Body) templateInput {
	in := templateInput{cardFields: readCardFields(b)}
	switch k.member {
	case "player_character":
		in.shortDesc, in.story = b.Str("short_desc", true), b.Str("story", true)
		b.UUID("location_id")
		in.bound = b.UUID("bound_user_id")
	case "game_item":
		in.quest = b.Str("quest_html_mark", true)
	}
	in.owned = readOwnedLinks(b, k.owned)
	return in
}

func withTemplateTag(tags []string) []string {
	out := []string{}
	has := false
	for _, t := range tags {
		out = append(out, t)
		has = has || t == templateTag
	}
	if !has {
		out = append(out, templateTag)
	}
	return out
}

// templateOwnership — вещи шаблона прежним владением; все они должны быть в том же наборе.
func templateOwnership(ctx context.Context, tx pgx.Tx, pack uuid.UUID, column string, owner uuid.UUID, links []ownedLink) error {
	if len(links) > 0 {
		ids := make([]uuid.UUID, len(links))
		for i, l := range links {
			ids[i] = l.ItemID
		}
		var found []uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(entity_id), '{}') FROM entity_pack_member
			WHERE pack_id = $1 AND entity_kind = 'game_item' AND entity_id = ANY($2)`, pack, ids).Scan(&found); err != nil {
			return err
		}
		var missing []string
		for _, id := range ids {
			if !containsID(found, id) {
				missing = append(missing, id.String())
			}
		}
		if len(missing) > 0 {
			return errBadRequest("Некоторые предметы не найдены в паке: " + pyList(missing))
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM item_ownership WHERE `+column+` = $1`, owner); err != nil {
		return err
	}
	for _, l := range links {
		var linkID uuid.UUID
		var character, npc, item *uuid.UUID
		var cName, nName, iName *string
		err := tx.QueryRow(ctx, `SELECT o.id, o.character_id, o.npc_id, o.owner_item_id, c.name, n.name, i.name
			FROM item_ownership o LEFT JOIN player_character c ON c.id = o.character_id
			LEFT JOIN npc n ON n.id = o.npc_id LEFT JOIN game_item i ON i.id = o.owner_item_id
			WHERE o.item_id = $1 LIMIT 1`, l.ItemID).Scan(&linkID, &character, &npc, &item, &cName, &nName, &iName)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			if !l.Take {
				var who map[string]any
				switch {
				case character != nil && cName != nil:
					who = map[string]any{"type": "character", "id": character.String(), "name": *cName}
				case npc != nil && nName != nil:
					who = map[string]any{"type": "npc", "id": npc.String(), "name": *nName}
				case item != nil && iName != nil:
					who = map[string]any{"type": "item", "id": item.String(), "name": *iName}
				}
				return alreadyOwned(l.ItemID, who)
			}
			if _, err := tx.Exec(ctx, `DELETE FROM item_ownership WHERE id = $1`, linkID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO item_ownership (id, item_id, %s, qty, equipped)
			VALUES ($1, $2, $3, 1, false)`, column), uuid.New(), l.ItemID, owner); err != nil {
			return err
		}
	}
	return nil
}

func containsID(list []uuid.UUID, id uuid.UUID) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}

func (s *Server) templateSave(k templateKind, update bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.master(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		ctx := r.Context()
		pack, rules, err := s.pack(ctx, r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		var id uuid.UUID
		if update {
			if id, err = PathID(r, k.param); err == nil {
				_, err = k.load(ctx, s, s.DB, pack, id)
			}
			if err != nil {
				s.answer(w, r, nil, err)
				return
			}
		}
		form, err := readCardForm(r, "icon_file", "img_file")
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		b, err := form.body()
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		in := readTemplate(k, b)
		in.form = form
		if err := b.Err(); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		res, err := s.check(ctx, rules, k.entity, in.cardFields)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		if !res.OK && !in.Force {
			s.answer(w, r, withObject(res, k.key, nil), nil)
			return
		}
		sent := in.Tags
		if res.Result != nil && len(res.Result.Tags) > 0 {
			sent = res.Result.Tags
		}
		tags := withTemplateTag(sent)
		out, err := inTx(ctx, s, func(tx pgx.Tx) (any, error) {
			if !update {
				id = uuid.New()
			}
			icon, err := s.image(in.form, "icon_file", k.folder+"/icon", id, in.IconURL)
			if err != nil {
				return nil, err
			}
			img, err := s.image(in.form, "img_file", k.folder+"/img", id, in.ImgURL)
			if err != nil {
				return nil, err
			}
			if err := s.writeTemplate(ctx, tx, k, update, id, in, res.Result.Data, tags, icon, img); err != nil {
				return nil, err
			}
			if !update {
				if _, err := tx.Exec(ctx, `INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id)
					VALUES ($1, $2, $3, $4)`, uuid.New(), pack, k.member, id); err != nil {
					return nil, err
				}
			}
			if err := templateOwnership(ctx, tx, pack, k.owner, id, in.owned); err != nil {
				return nil, err
			}
			return k.load(ctx, s, tx, pack, id)
		})
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		s.answer(w, r, withObject(res, k.key, out), nil)
	}
}

// writeTemplate — запись самого шаблона. Правка меняет только присланное не пустым;
// картинки берутся из карточки как есть.
func (s *Server) writeTemplate(ctx context.Context, tx pgx.Tx, k templateKind, update bool, id uuid.UUID,
	in templateInput, data map[string]any, tags []string, icon, img *string) error {
	var err error
	switch {
	case k.member == "npc" && !update:
		_, err = tx.Exec(ctx, `INSERT INTO npc (id, name, description_for_master, description_for_players, icon_url, img_url,
			data, tags) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			id, in.Name, in.DescriptionForMaster, in.DescriptionForPlayers, icon, img, jsonText(data), jsonText(tags))
	case k.member == "game_item" && !update:
		_, err = tx.Exec(ctx, `INSERT INTO game_item (id, name, description_for_master, description_for_players, icon_url,
			img_url, quest_html_mark, data, tags) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			id, in.Name, in.DescriptionForMaster, in.DescriptionForPlayers, icon, img, in.quest, jsonText(data), jsonText(tags))
	case k.member == "player_character" && !update:
		_, err = tx.Exec(ctx, `INSERT INTO player_character (id, name, short_desc, story, icon_url, img_url, bound_user_id,
			data, tags) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			id, in.Name, in.shortDesc, in.story, icon, img, in.bound, jsonText(data), jsonText(tags))
	case k.member == "npc":
		_, err = tx.Exec(ctx, `UPDATE npc SET name = $2, description_for_master = coalesce($3, description_for_master),
			description_for_players = coalesce($4, description_for_players), icon_url = $5, img_url = $6, data = $7, tags = $8
			WHERE id = $1`, id, in.Name, in.DescriptionForMaster, in.DescriptionForPlayers, icon, img, jsonText(data), jsonText(tags))
	case k.member == "game_item":
		_, err = tx.Exec(ctx, `UPDATE game_item SET name = $2, description_for_master = coalesce($3, description_for_master),
			description_for_players = coalesce($4, description_for_players), icon_url = $5, img_url = $6,
			quest_html_mark = coalesce($7, quest_html_mark), data = $8, tags = $9 WHERE id = $1`,
			id, in.Name, in.DescriptionForMaster, in.DescriptionForPlayers, icon, img, in.quest, jsonText(data), jsonText(tags))
	default:
		_, err = tx.Exec(ctx, `UPDATE player_character SET name = $2, short_desc = coalesce($3, short_desc),
			story = coalesce($4, story), bound_user_id = coalesce($5, bound_user_id), icon_url = $6, img_url = $7,
			data = $8, tags = $9 WHERE id = $1`, id, in.Name, in.shortDesc, in.story, in.bound, icon, img, jsonText(data), jsonText(tags))
	}
	return err
}

func (s *Server) templateDelete(k templateKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.master(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		ctx := r.Context()
		pack, _, err := s.pack(ctx, r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		id, err := PathID(r, k.param)
		if err == nil {
			_, err = k.load(ctx, s, s.DB, pack, id)
		}
		if err == nil {
			// Строка состава набора остаётся, как у Python.
			_, err = s.DB.Exec(ctx, `DELETE FROM `+k.table()+` WHERE id = $1`, id)
		}
		s.answer(w, r, map[string]bool{"ok": true}, err)
	}
}

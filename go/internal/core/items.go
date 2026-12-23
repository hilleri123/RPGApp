package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Предметы сценария: как их отдаёт Python (GameItemOut, GameItemWithOwnerShort).

// itemOut — карточка предмета. owned_items у предмета всегда пуст: вложения отдаются иначе.
type itemOut struct {
	Name                  string         `json:"name"`
	Tags                  []string       `json:"tags"`
	DescriptionForMaster  *string        `json:"description_for_master"`
	DescriptionForPlayers *string        `json:"description_for_players"`
	IconURL               *string        `json:"icon_url"`
	ImgURL                *string        `json:"img_url"`
	QuestHTMLMark         *string        `json:"quest_html_mark"`
	CardVersion           *string        `json:"card_version"`
	ID                    uuid.UUID      `json:"id"`
	SourceEntityID        *uuid.UUID     `json:"source_entity_id"`
	CopiedFrom            *uuid.UUID     `json:"copied_from"`
	Data                  map[string]any `json:"data"`
	OwnedItems            []itemOut      `json:"owned_items"`
}

const itemColumns = `game_item.id, game_item.name, game_item.tags, game_item.description_for_master,
	game_item.description_for_players, game_item.icon_url, game_item.img_url, game_item.quest_html_mark,
	game_item.source_entity_id, game_item.copied_from, game_item.data::text, game_item.scenario_id`

// itemRow — предмет с его сценарием (в ответ сценарий не идёт).
type itemRow struct {
	itemOut
	scenario *uuid.UUID
}

func scanItem(row pgx.Row, extra ...any) (itemRow, error) {
	var it itemRow
	var data *string
	err := row.Scan(append([]any{&it.ID, &it.Name, &it.Tags, &it.DescriptionForMaster, &it.DescriptionForPlayers,
		&it.IconURL, &it.ImgURL, &it.QuestHTMLMark, &it.SourceEntityID, &it.CopiedFrom, &data, &it.scenario}, extra...)...)
	if err != nil {
		return it, err
	}
	it.IconURL, it.ImgURL = httpURL(it.IconURL), httpURL(it.ImgURL)
	it.Data = jsonObject(data)
	it.OwnedItems = []itemOut{}
	return it, nil
}

// jsonObject — JSON-объект из базы с числами как есть; null и не объект — пустой.
func jsonObject(raw *string) map[string]any {
	out := map[string]any{}
	if raw != nil {
		var v map[string]any
		if decodeNumbers([]byte(*raw), &v) == nil && v != nil {
			out = v
		}
	}
	return out
}

var itemNotFound = failure{status: http.StatusNotFound, detail: "Предмет не найден"}

func (s *Server) item(ctx context.Context, q querier, scenario, id uuid.UUID) (itemOut, error) {
	return s.itemIn(ctx, q, "scenario_id = $2", scenario, id, itemNotFound)
}

// itemIn — предмет в границах scope (условие на $2).
func (s *Server) itemIn(ctx context.Context, q querier, where string, scope, id uuid.UUID, notFound error) (itemOut, error) {
	it, err := scanItem(q.QueryRow(ctx, `SELECT `+itemColumns+` FROM game_item WHERE id = $1 AND `+where, id, scope))
	if errors.Is(err, pgx.ErrNoRows) {
		return it.itemOut, notFound
	}
	return it.itemOut, err
}

func (it itemOut) stamp() (itemOut, error) {
	it.CardVersion = nil
	v, err := fingerprint(it)
	it.CardVersion = &v
	return it, err
}

// ── владелец предмета в списке ─────────────────────────────────────────────────

type itemOwnerShort struct {
	Type    string    `json:"type"`
	ID      uuid.UUID `json:"id"`
	Name    string    `json:"name"`
	IconURL *string   `json:"icon_url"`
	ImgURL  *string   `json:"img_url"`
}

type itemWithOwner struct {
	Name                  string          `json:"name"`
	Tags                  []string        `json:"tags"`
	DescriptionForMaster  *string         `json:"description_for_master"`
	DescriptionForPlayers *string         `json:"description_for_players"`
	IconURL               *string         `json:"icon_url"`
	ImgURL                *string         `json:"img_url"`
	QuestHTMLMark         *string         `json:"quest_html_mark"`
	ID                    uuid.UUID       `json:"id"`
	Owner                 *itemOwnerShort `json:"owner"`
	ExposureNames         []string        `json:"exposure_names"`
}

// itemOwners — владельцы предметов: хозяин контейнера, общий контейнер, прежнее владение
// персонажем, НПС или другим предметом (build_owner у Python).
func itemOwners(ctx context.Context, q querier, items []uuid.UUID) (map[uuid.UUID]*itemOwnerShort, error) {
	out := map[uuid.UUID]*itemOwnerShort{}
	if len(items) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `
		SELECT o.item_id,
			c.id, c.name, c.icon_url, c.img_url,
			n.id, n.name, n.icon_url, n.img_url,
			oi.id, oi.name, oi.icon_url, oi.img_url
		FROM item_ownership o
		LEFT JOIN player_character c ON c.id = o.character_id
		LEFT JOIN npc n ON n.id = o.npc_id
		LEFT JOIN game_item oi ON oi.id = o.owner_item_id
		WHERE o.item_id = ANY($1)`, items)
	if err != nil {
		return nil, err
	}
	type who struct {
		id              *uuid.UUID
		name, icon, img *string
	}
	for rows.Next() {
		var item uuid.UUID
		var c, n, oi who
		if err := rows.Scan(&item, &c.id, &c.name, &c.icon, &c.img, &n.id, &n.name, &n.icon, &n.img,
			&oi.id, &oi.name, &oi.icon, &oi.img); err != nil {
			rows.Close()
			return nil, err
		}
		for _, x := range []struct {
			kind string
			w    who
		}{{"character", c}, {"npc", n}, {"item", oi}} {
			if x.w.id != nil {
				out[item] = &itemOwnerShort{Type: x.kind, ID: *x.w.id, Name: deref(x.w.name),
					IconURL: httpURL(x.w.icon), ImgURL: httpURL(x.w.img)}
				break
			}
		}
		if _, ok := out[item]; !ok {
			out[item] = nil // владение есть, но владелец пропал: дальше не ищем
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Предмет в контейнере: владелец — хозяин контейнера, у общего — сам контейнер.
	rows, err = q.Query(ctx, `
		SELECT l.item_id, inv.id, inv.name, inv.character_id,
			c.id, c.name, c.icon_url, c.img_url, n.id, n.name, n.icon_url, n.img_url
		FROM inventory_item l JOIN inventory inv ON inv.id = l.inventory_id
		LEFT JOIN player_character c ON c.id = inv.character_id
		LEFT JOIN npc n ON n.id = inv.npc_id
		WHERE l.item_id = ANY($1)`, items)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item, inv uuid.UUID
		var invName string
		var invCharacter *uuid.UUID
		var c, n who
		if err := rows.Scan(&item, &inv, &invName, &invCharacter, &c.id, &c.name, &c.icon, &c.img,
			&n.id, &n.name, &n.icon, &n.img); err != nil {
			return nil, err
		}
		if _, owned := out[item]; owned {
			continue
		}
		holder := c
		if holder.id == nil {
			holder = n
		}
		if holder.id != nil {
			kind := "npc"
			if invCharacter != nil {
				kind = "character"
			}
			out[item] = &itemOwnerShort{Type: kind, ID: *holder.id, Name: deref(holder.name),
				IconURL: httpURL(holder.icon), ImgURL: httpURL(holder.img)}
		} else {
			out[item] = &itemOwnerShort{Type: "container", ID: inv, Name: invName}
		}
	}
	return out, rows.Err()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// exposureNames — в каких заготовках сцен объект (через таблицу связи).
func exposureNames(ctx context.Context, q querier, link, column string, ids []uuid.UUID) (map[uuid.UUID][]string, error) {
	out := map[uuid.UUID][]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT l.`+column+`, e.name FROM `+link+` l JOIN scene_exposure e ON e.id = l.scene_exposure_id
		WHERE l.`+column+` = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = append(out[id], name)
	}
	return out, rows.Err()
}

// ── содержимое контейнеров владельца ───────────────────────────────────────────

type containerItemOut struct {
	itemOut
	Qty      int  `json:"qty"`
	Equipped bool `json:"equipped"`
}

// MarshalJSON — ContainerItemOut: поля предмета по порядку модели, потом qty и equipped.
func (c containerItemOut) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(c.itemOut)
	if err != nil {
		return nil, err
	}
	text := string(raw)
	qty, _ := json.Marshal(c.Qty)
	equipped, _ := json.Marshal(c.Equipped)
	return parseOrdered(&text).with("qty", qty).with("equipped", equipped).MarshalJSON()
}

type containerOut struct {
	ID            uuid.UUID          `json:"id"`
	ScenarioID    *uuid.UUID         `json:"scenario_id"`
	Name          string             `json:"name"`
	Data          map[string]any     `json:"data"`
	OwnerType     *string            `json:"owner_type"`
	OwnerID       *uuid.UUID         `json:"owner_id"`
	OpenToPlayers bool               `json:"open_to_players"`
	IsDefault     bool               `json:"is_default"`
	SortOrder     int                `json:"sort_order"`
	Items         []containerItemOut `json:"items"`
}

// ownerContainers — контейнеры владельца, основной первым, с предметами по порядку стопок.
func ownerContainers(ctx context.Context, q querier, column string, owner uuid.UUID) ([]containerOut, error) {
	return loadContainers(ctx, q, `WHERE `+column+` = $1 ORDER BY is_default DESC, sort_order, name`, owner)
}

// loadContainers — контейнеры по условию (WHERE … ORDER BY …) вместе с предметами.
func loadContainers(ctx context.Context, q querier, where string, args ...any) ([]containerOut, error) {
	rows, err := q.Query(ctx, `SELECT id, scenario_id, name, data::text, character_id, npc_id, open_to_players, is_default,
		sort_order FROM inventory `+where, args...)
	if err != nil {
		return nil, err
	}
	containers, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (containerOut, error) {
		var c containerOut
		var data *string
		var character, npc *uuid.UUID
		err := r.Scan(&c.ID, &c.ScenarioID, &c.Name, &data, &character, &npc, &c.OpenToPlayers, &c.IsDefault, &c.SortOrder)
		c.Data = jsonObject(data)
		switch {
		case character != nil:
			t := "character"
			c.OwnerType, c.OwnerID = &t, character
		case npc != nil:
			t := "npc"
			c.OwnerType, c.OwnerID = &t, npc
		}
		c.Items = []containerItemOut{}
		return c, err
	})
	if err != nil || len(containers) == 0 {
		return containers, err
	}
	ids := make([]uuid.UUID, len(containers))
	at := map[uuid.UUID]int{}
	for i, c := range containers {
		ids[i], at[c.ID] = c.ID, i
	}
	rows, err = q.Query(ctx, `SELECT `+itemColumns+`, l.inventory_id, l.qty, l.equipped FROM inventory_item l
		JOIN game_item ON game_item.id = l.item_id WHERE l.inventory_id = ANY($1) ORDER BY l.id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var inv uuid.UUID
		var qty int
		var equipped bool
		it, err := scanItem(rows, &inv, &qty, &equipped)
		if err != nil {
			return nil, err
		}
		if qty == 0 {
			qty = 1
		}
		c := &containers[at[inv]]
		c.Items = append(c.Items, containerItemOut{itemOut: it.itemOut, Qty: qty, Equipped: equipped})
	}
	return containers, rows.Err()
}

// ownedItems — плоский список предметов владельца: из контейнеров и из прежнего владения, без повторов.
func ownedItems(ctx context.Context, q querier, column string, owner uuid.UUID, containers []containerOut) ([]itemOut, error) {
	out := []itemOut{}
	seen := map[uuid.UUID]bool{}
	for _, c := range containers {
		for _, it := range c.Items {
			if !seen[it.ID] {
				seen[it.ID] = true
				out = append(out, it.itemOut)
			}
		}
	}
	rows, err := q.Query(ctx, `SELECT `+itemColumns+` FROM item_ownership o JOIN game_item ON game_item.id = o.item_id
		WHERE o.`+column+` = $1`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		if !seen[it.ID] {
			seen[it.ID] = true
			out = append(out, it.itemOut)
		}
	}
	return out, rows.Err()
}

// ── ручки /scenarios/{id}/items (app/routes/game_items.py) ─────────────────────

func (s *Server) itemRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /scenarios/{scenario_id}/items/validate", s.validateRoute("item"))
	mux.HandleFunc("GET /scenarios/{scenario_id}/items", s.listItems)
	mux.HandleFunc("GET /scenarios/{scenario_id}/items/{item_id}", s.getItem)
	mux.HandleFunc("POST /scenarios/{scenario_id}/items", s.createItem)
	mux.HandleFunc("PUT /scenarios/{scenario_id}/items/{item_id}", s.updateItem)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/items/{item_id}", s.deleteItem)
	mux.HandleFunc("POST /scenarios/{scenario_id}/items/{item_id}/reset-owner", s.resetItemOwner)
}

func (s *Server) listItems(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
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
	ctx := r.Context()
	rows, err := s.DB.Query(ctx, `SELECT `+itemColumns+` FROM game_item WHERE scenario_id = $1
		ORDER BY name OFFSET $2 LIMIT $3`, sc.ID, skip, limit)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (itemRow, error) { return scanItem(r) })
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ids := make([]uuid.UUID, len(found))
	for i, it := range found {
		ids[i] = it.ID
	}
	owners, err := itemOwners(ctx, s.DB, ids)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	names, err := exposureNames(ctx, s.DB, "scene_exposure_item", "item_id", ids)
	out := make([]itemWithOwner, len(found))
	for i, it := range found {
		out[i] = itemWithOwner{Name: it.Name, Tags: it.Tags, DescriptionForMaster: it.DescriptionForMaster,
			DescriptionForPlayers: it.DescriptionForPlayers, IconURL: it.IconURL, ImgURL: it.ImgURL,
			QuestHTMLMark: it.QuestHTMLMark, ID: it.ID, Owner: owners[it.ID], ExposureNames: names[it.ID]}
		if out[i].ExposureNames == nil {
			out[i].ExposureNames = []string{}
		}
	}
	s.answer(w, r, out, err)
}

func (s *Server) getItem(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "item_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	it, err := s.item(r.Context(), s.DB, sc.ID, id)
	if err == nil {
		it, err = it.stamp()
	}
	s.answer(w, r, it, err)
}

type itemInput struct {
	cardFields
	questMark *string
	contained []ownedLink
	form      cardForm
}

func readItem(r *http.Request) (itemInput, error) {
	form, err := readCardForm(r, "icon_file", "img_file")
	if err != nil {
		return itemInput{}, err
	}
	b, err := form.body()
	if err != nil {
		return itemInput{}, err
	}
	in := itemInput{cardFields: readCardFields(b), form: form}
	in.questMark = b.Str("quest_html_mark", true)
	in.contained = readOwnedLinks(b, "contained_items")
	return in, b.Err()
}

func (s *Server) createItem(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readItem(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	res, err := s.check(ctx, e.Scenario, "item", in.cardFields)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !res.OK && !in.Force {
		s.answer(w, r, withObject(res, "item", nil), nil)
		return
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (itemOut, error) {
		id := uuid.New()
		tags, err := NewTags(ctx, tx, r, e.Scenario.ID, res.Result.Tags)
		if err != nil {
			return itemOut{}, err
		}
		icon, err := s.image(in.form, "icon_file", "item/icon", id, in.IconURL)
		if err != nil {
			return itemOut{}, err
		}
		img, err := s.image(in.form, "img_file", "item/img", id, in.ImgURL)
		if err != nil {
			return itemOut{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO game_item (id, scenario_id, name, description_for_master,
			description_for_players, icon_url, img_url, quest_html_mark, data, tags)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			id, e.Scenario.ID, in.Name, in.DescriptionForMaster, in.DescriptionForPlayers, icon, img, in.questMark,
			jsonText(res.Result.Data), jsonOrNull(tags)); err != nil {
			return itemOut{}, err
		}
		if err := FrontTags(ctx, tx, e.Scenario.ID, FrontItem, id, nil, tags); err != nil {
			return itemOut{}, err
		}
		if err := applyContained(ctx, tx, e.Scenario.ID, id, in.contained); err != nil {
			return itemOut{}, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return itemOut{}, err
		}
		return s.item(ctx, tx, e.Scenario.ID, id)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"items"}, nil)
	s.answer(w, r, withObject(res, "item", out), nil)
}

func (s *Server) updateItem(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "item_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.item(ctx, s.DB, e.Scenario.ID, id); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readItem(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var res upsertResult
	out, err := inTx(ctx, s, func(tx pgx.Tx) (*itemOut, error) {
		cur, err := s.item(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return nil, err
		}
		if err := checkCard(cur, in.CardVersion); err != nil {
			return nil, err
		}
		if res, err = s.check(ctx, e.Scenario, "item", in.cardFields); err != nil {
			return nil, err
		}
		if !res.OK && !in.Force {
			return nil, nil
		}
		b := in.b
		master, players, mark := cur.DescriptionForMaster, cur.DescriptionForPlayers, cur.QuestHTMLMark
		if b.Has("description_for_master") && in.DescriptionForMaster != nil {
			master = in.DescriptionForMaster
		}
		if b.Has("description_for_players") && in.DescriptionForPlayers != nil {
			players = in.DescriptionForPlayers
		}
		if b.Has("quest_html_mark") && in.questMark != nil {
			mark = in.questMark
		}
		icon, err := s.image(in.form, "icon_file", "item/icon", id, in.IconURL)
		if err != nil {
			return nil, err
		}
		img, err := s.image(in.form, "img_file", "item/img", id, in.ImgURL)
		if err != nil {
			return nil, err
		}
		tags := res.Result.Tags
		if _, err := tx.Exec(ctx, `UPDATE game_item SET name = $2, description_for_master = $3,
			description_for_players = $4, icon_url = $5, img_url = $6, quest_html_mark = $7, data = $8, tags = $9
			WHERE id = $1`, id, in.Name, master, players, icon, img, mark, jsonText(res.Result.Data), jsonText(tags)); err != nil {
			return nil, err
		}
		if err := FrontTags(ctx, tx, e.Scenario.ID, FrontItem, id, cur.Tags, tags); err != nil {
			return nil, err
		}
		if err := applyContained(ctx, tx, e.Scenario.ID, id, in.contained); err != nil {
			return nil, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return nil, err
		}
		fresh, err := s.item(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return nil, err
		}
		stamped, err := fresh.stamp()
		res.CardVersion = stamped.CardVersion
		return &fresh, err
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if out == nil {
		s.answer(w, r, withObject(res, "item", nil), nil)
		return
	}
	s.notify(ctx, e.Scenario, []string{"items"}, nil)
	s.answer(w, r, withObject(res, "item", out), nil)
}

func (s *Server) deleteItem(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "item_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		cur, err := s.item(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return struct{}{}, err
		}
		if err := launchedDeletable(e.Scenario, cur.SourceEntityID); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM game_item WHERE id = $1`, id); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, TouchEdited(ctx, tx, e.Scenario.ID)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"items"}, &id)
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

func (s *Server) resetItemOwner(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "item_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := s.item(ctx, tx, e.Scenario.ID, id); err != nil {
			return struct{}{}, err
		}
		_, err := tx.Exec(ctx, `DELETE FROM item_ownership WHERE item_id = $1`, id)
		return struct{}{}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

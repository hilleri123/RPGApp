package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Контейнеры предметов в редакторе сценария — app/routes/containers.py и app/services/inventory_service.py.
// В идущей игре они правятся действиями сокета, а здесь — по HTTP в очереди стола.

var (
	containerNotFound = failure{status: http.StatusNotFound, detail: "Контейнер не найден"}
	itemNotFoundHere  = failure{status: http.StatusNotFound, detail: "Предмет не найден"}
)

func (s *Server) containerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/containers", s.listContainers)
	mux.HandleFunc("POST /scenarios/{scenario_id}/containers", s.createContainer)
	mux.HandleFunc("PATCH /scenarios/{scenario_id}/containers/{container_id}", s.updateContainer)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/containers/{container_id}", s.deleteContainer)
	mux.HandleFunc("POST /scenarios/{scenario_id}/containers/{container_id}/items", s.putContainerItem)
}

// containerInScenario — условие «контейнер этого сценария»: общий, персонажа сценария или его НПС.
const containerInScenario = `(scenario_id = $1 OR character_id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)
	OR npc_id IN (SELECT id FROM npc WHERE scenario_id = $1))`

var containersFields = []string{"characters", "npcs"}

func containerByID(ctx context.Context, q querier, id uuid.UUID) (containerOut, error) {
	list, err := loadContainers(ctx, q, `WHERE id = $1`, id)
	if err != nil {
		return containerOut{}, err
	}
	if len(list) == 0 {
		return containerOut{}, containerNotFound
	}
	return list[0], nil
}

// containerOf — контейнер из пути, если он в этом сценарии.
func containerOf(ctx context.Context, q querier, r *http.Request, scenario uuid.UUID) (uuid.UUID, error) {
	id, err := PathID(r, "container_id")
	if err != nil {
		return id, err
	}
	var found bool
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory WHERE id = $2 AND `+containerInScenario+`)`, scenario, id).Scan(&found)
	if err == nil && !found {
		err = containerNotFound
	}
	return id, err
}

func (s *Server) listContainers(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	q := &query{r: r}
	character, npc, shared := q.UUID("character_id"), q.UUID("npc_id"), q.Bool("shared")
	// Ошибки пути и параметров FastAPI отдаёт разом; отказ в доступе — раньше них.
	if err != nil {
		var f failure
		if errors.As(err, &f) && f.problems != nil {
			err = mergeProblems(err, q.Err())
		}
		s.answer(w, r, nil, err)
		return
	}
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	where, args := `WHERE `+containerInScenario, []any{sc.ID}
	switch {
	case character != nil:
		where, args = where+` AND character_id = $2`, append(args, *character)
	case npc != nil:
		where, args = where+` AND npc_id = $2`, append(args, *npc)
	case shared != nil && *shared:
		where += ` AND character_id IS NULL AND npc_id IS NULL`
	}
	list, err := loadContainers(r.Context(), s.DB, where+` ORDER BY ctid`, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	// Порядок как у sorted() в Python: основной первым, потом sort_order и имя по кодам символов.
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.IsDefault != b.IsDefault {
			return a.IsDefault
		}
		if a.SortOrder != b.SortOrder {
			return a.SortOrder < b.SortOrder
		}
		return a.Name < b.Name
	})
	s.answer(w, r, orEmpty(list), nil)
}

// strictBool — bool без null (поле со значением по умолчанию у pydantic).
func strictBool(b *Body, name string) bool {
	if b.Has(name) && b.Raw(name) == nil {
		b.bad(name, "bool_type", "Input should be a valid boolean")
		return false
	}
	v := b.LaxBool(name)
	return v != nil && *v
}

// ownerInScenario — владелец нового контейнера из этого сценария.
func ownerInScenario(ctx context.Context, q querier, scenario uuid.UUID, character, npc *uuid.UUID) error {
	if character != nil {
		var in bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM character_scenario WHERE character_id = $1 AND scenario_id = $2)`,
			*character, scenario).Scan(&in); err != nil {
			return err
		}
		if !in {
			return failure{status: http.StatusNotFound, detail: "Персонаж не в этом сценарии"}
		}
	}
	if npc != nil {
		var in bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM npc WHERE id = $1 AND scenario_id = $2)`, *npc, scenario).
			Scan(&in); err != nil {
			return err
		}
		if !in {
			return failure{status: http.StatusNotFound, detail: "НПС не в этом сценарии"}
		}
	}
	return nil
}

func (s *Server) createContainer(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	name := b.Str("name", false)
	character, npc := b.UUID("character_id"), b.UUID("npc_id")
	open := strictBool(b, "open_to_players")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if err := ownerInScenario(ctx, s.DB, e.Scenario.ID, character, npc); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if character != nil && npc != nil {
		s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "Контейнер принадлежит одному владельцу"})
		return
	}
	title := pyStrip(orDefault(name, ""))
	if title == "" {
		title = "Контейнер"
	}
	if character != nil || npc != nil {
		open = false
	}
	id := uuid.New()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (containerOut, error) {
		if character != nil {
			if _, err := defaultContainer(ctx, tx, &e.Scenario.ID, "character_id", *character); err != nil {
				return containerOut{}, err
			}
		}
		if npc != nil {
			if _, err := defaultContainer(ctx, tx, &e.Scenario.ID, "npc_id", *npc); err != nil {
				return containerOut{}, err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO inventory (id, scenario_id, name, character_id, npc_id, data, open_to_players,
				is_default, sort_order, membership_token, version, changed_at)
			VALUES ($1, $2, $3, $4, $5, '{}', $6, false, 0, $7, 1, now())`,
			id, e.Scenario.ID, title, character, npc, open, uuid.New()); err != nil {
			return containerOut{}, err
		}
		return containerByID(ctx, tx, id)
	})
	e.Release()
	if err == nil {
		s.notify(ctx, e.Scenario, containersFields, nil)
	}
	s.answer(w, r, out, err)
}

func (s *Server) updateContainer(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, idErr := PathID(r, "container_id")
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, mergeProblems(idErr, err))
		return
	}
	name := b.Str("name", true)
	open := b.LaxBool("open_to_players")
	var data map[string]any
	if b.Raw("data") != nil {
		data = b.Object("data")
	}
	if err := mergeProblems(idErr, b.Err()); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := containerOf(ctx, s.DB, r, e.Scenario.ID); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var saved *string
	if data != nil {
		rule, err := checkedRule(e.Scenario.RuleID)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		res, err := s.Rules.CheckCard(ctx, rule, "container", EntityPayload{Data: data, Tags: []string{}})
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		if !res.OK {
			s.answer(w, r, nil, detailed{status: http.StatusUnprocessableEntity, detail: issuesOf(res.Issues)})
			return
		}
		text := jsonText(res.Result.Data)
		saved = &text
	}
	var title *string
	if name != nil {
		if t := pyStrip(*name); t != "" {
			title = &t
		}
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (containerOut, error) {
		if _, err := tx.Exec(ctx, `UPDATE inventory SET name = coalesce($2, name),
				open_to_players = CASE WHEN $3::bool IS NOT NULL AND character_id IS NULL AND npc_id IS NULL
					THEN $3::bool ELSE open_to_players END,
				data = coalesce($4::text::json, data)
			WHERE id = $1`, id, title, open, saved); err != nil {
			return containerOut{}, err
		}
		return containerByID(ctx, tx, id)
	})
	e.Release()
	if err == nil {
		s.notify(ctx, e.Scenario, containersFields, nil)
	}
	s.answer(w, r, out, err)
}

func (s *Server) deleteContainer(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id, err := containerOf(ctx, s.DB, r, e.Scenario.ID)
	if err == nil {
		_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) { return struct{}{}, dropContainer(ctx, tx, id) })
	}
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"characters", "npcs", "items"}, nil)
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

// dropContainer — delete_container: предметы уходят в основной контейнер владельца, у общего — становятся свободными.
func dropContainer(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	var scenario, character, npc *uuid.UUID
	var isDefault bool
	err := tx.QueryRow(ctx, `SELECT scenario_id, character_id, npc_id, is_default FROM inventory WHERE id = $1`, id).
		Scan(&scenario, &character, &npc, &isDefault)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if isDefault {
		return failure{status: http.StatusBadRequest, detail: "Основной контейнер удалить нельзя"}
	}
	rows, err := tx.Query(ctx, `SELECT item_id, qty, equipped FROM inventory_item WHERE inventory_id = $1 ORDER BY ctid`, id)
	if err != nil {
		return err
	}
	type link struct {
		item     uuid.UUID
		qty      int
		equipped bool
	}
	links, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (link, error) {
		var l link
		return l, r.Scan(&l.item, &l.qty, &l.equipped)
	})
	if err != nil {
		return err
	}
	var target *uuid.UUID
	switch {
	case character != nil:
		t, err := defaultContainer(ctx, tx, scenario, "character_id", *character)
		if err != nil {
			return err
		}
		target = &t
	case npc != nil:
		t, err := defaultContainer(ctx, tx, scenario, "npc_id", *npc)
		if err != nil {
			return err
		}
		target = &t
	}
	if target != nil {
		for _, l := range links {
			if _, err := placeItem(ctx, tx, l.item, *target, &l.qty, &l.equipped); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(ctx, `DELETE FROM inventory WHERE id = $1`, id)
	return err
}

func (s *Server) putContainerItem(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	_, idErr := PathID(r, "container_id")
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, mergeProblems(idErr, err))
		return
	}
	b.Required("item_id")
	if b.Has("item_id") && b.Raw("item_id") == nil {
		b.bad("item_id", "uuid_type", "UUID input should be a string, bytes or UUID object")
	}
	item := b.UUID("item_id")
	qty := b.IntOrNil("qty")
	if err := mergeProblems(idErr, b.Err()); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id, err := containerOf(ctx, s.DB, r, e.Scenario.ID)
	if err == nil {
		var scenario *uuid.UUID
		err = s.DB.QueryRow(ctx, `SELECT scenario_id FROM game_item WHERE id = $1`, *item).Scan(&scenario)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && scenario != nil && *scenario != e.Scenario.ID) {
			err = itemNotFoundHere
		}
	}
	var out containerOut
	if err == nil {
		out, err = inTx(ctx, s, func(tx pgx.Tx) (containerOut, error) {
			if err := moveItem(ctx, tx, *item, id, qty); err != nil {
				return containerOut{}, err
			}
			return containerByID(ctx, tx, id)
		})
	}
	e.Release()
	if err == nil {
		s.notify(ctx, e.Scenario, []string{"characters", "npcs", "items"}, nil)
	}
	s.answer(w, r, out, err)
}

// moveItem — move_item: предмет или часть стопки в контейнер. Часть отделяется новой строкой предмета.
func moveItem(ctx context.Context, tx pgx.Tx, item, container uuid.UUID, qty *int) error {
	current, err := linkOf(ctx, tx, item)
	if err != nil {
		return err
	}
	if current == nil {
		_, err := placeItem(ctx, tx, item, container, qty, nil)
		return err
	}
	have := current.qty
	if have == 0 {
		have = 1
	}
	take := have
	if qty != nil {
		take = *qty
	}
	if take < 1 || take > have {
		return failure{status: http.StatusBadRequest, detail: fmt.Sprintf("В стопке %d, перенести %d нельзя", have, take)}
	}
	if current.inventory == container {
		return nil
	}
	if take == have {
		_, err := placeItem(ctx, tx, item, container, &have, nil)
		return err
	}
	// Та же вещь, только отделённая от стопки: теги игры она не получает, иначе не слилась бы обратно.
	part := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO game_item (id, name, description_for_master, description_for_players, icon_url, img_url,
			data, tags, quest_html_mark, scenario_id, copied_from, source_entity_id)
		SELECT $2, name, description_for_master, description_for_players, icon_url, img_url,
			coalesce(nullif(data::text, 'null')::json, '{}'::json), coalesce(nullif(tags::text, 'null')::json, '[]'::json),
			quest_html_mark, scenario_id, copied_from, source_entity_id FROM game_item WHERE id = $1`, item, part); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE inventory_item SET qty = $2 WHERE id = $1`, current.id, have-take); err != nil {
		return err
	}
	worn := false
	_, err = placeItem(ctx, tx, part, container, &take, &worn)
	return err
}

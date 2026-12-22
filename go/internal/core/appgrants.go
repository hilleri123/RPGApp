package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Предметы и одобрение заявки — app/routes/master_applications.py (grant-item, revoke, approve-and-create)
// и app/services/application_entity_service.py. Персонаж заявки получает свою копию предмета в основной
// контейнер; одинаковые копии ложатся одной стопкой.

const boundItemTag = "application_bound"

var errNoItem = errors.New("item not found")

func (s *Server) appGrantRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /master/applications/{application_id}/grant-item", s.grantApplicationItem)
	mux.HandleFunc("DELETE /master/applications/{application_id}/grant-item/{granted_item_id}", s.revokeApplicationItem)
	mux.HandleFunc("POST /master/applications/{application_id}/approve-and-create", s.approveApplication)
	mux.HandleFunc("PUT /master/applications/{application_id}", s.masterEditApplication)
}

// pyTagList — [str(t) for t in tags] плюс tag, если его нет.
func pyTagList(raw *string, tag string) []string {
	out := []string{}
	for _, t := range jsonList(raw) {
		if s, ok := t.(string); ok {
			out = append(out, s)
		} else {
			out = append(out, pyFormat(t))
		}
	}
	if !slices.Contains(out, tag) {
		out = append(out, tag)
	}
	return out
}

// pyTruthyJSON — копия поля json, если оно «истинно» у Python, иначе {}.
func pyTruthyJSON(raw *string) string {
	if raw == nil {
		return "{}"
	}
	var v any
	if json.Unmarshal([]byte(*raw), &v) != nil {
		return "{}"
	}
	switch x := v.(type) {
	case nil:
		return "{}"
	case map[string]any:
		if len(x) == 0 {
			return "{}"
		}
	case []any:
		if len(x) == 0 {
			return "{}"
		}
	case string:
		if x == "" {
			return "{}"
		}
	case bool:
		if !x {
			return "{}"
		}
	case float64:
		if x == 0 {
			return "{}"
		}
	}
	return *raw
}

// applicationScenarios — сценарии, где есть персонаж заявки: он сам и его копии.
func (s *Server) applicationScenarios(ctx context.Context, application uuid.UUID) ([]uuid.UUID, error) {
	var character *uuid.UUID
	err := s.DB.QueryRow(ctx, `SELECT player_character_id FROM character_application WHERE id = $1`, application).Scan(&character)
	if errors.Is(err, pgx.ErrNoRows) || character == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT cs.scenario_id FROM character_scenario cs
		JOIN player_character pc ON pc.id = cs.character_id
		WHERE pc.id = $1 OR pc.source_entity_id = $1 OR pc.copied_from = $1`, *character)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// queuedApplication — мастер, id заявки из пути и очередь идущих игр с её персонажем (application_queue
// у Python). Кривой id Python разбирает дважды, в очереди и в ручке, — и ошибка в ответе двойная.
func (s *Server) queuedApplication(w http.ResponseWriter, r *http.Request) (User, uuid.UUID, func(), error) {
	noop := func() {}
	u, err := s.master(w, r)
	if err != nil {
		return u, uuid.Nil, noop, err
	}
	id, err := PathID(r, "application_id")
	if err != nil {
		var f failure
		if errors.As(err, &f) && len(f.problems) > 0 {
			f.problems = append([]problem{f.problems[0]}, f.problems...)
			err = f
		}
		return u, id, noop, err
	}
	scenarios, err := s.applicationScenarios(r.Context(), id)
	if err != nil {
		return u, id, noop, err
	}
	release, err := s.LiveQueue(r.Context(), scenarios...)
	return u, id, release, err
}

// syncApplicationCharacter — персонаж заявки по её полям. Персонажа, который уже в каком-то
// сценарии, заявка не трогает: иначе откатила бы его назад.
func syncApplicationCharacter(ctx context.Context, tx pgx.Tx, application uuid.UUID) (uuid.UUID, error) {
	var name string
	var shortDesc, story, tags, data, icon, iconPath, img, imgPath *string
	var character *uuid.UUID
	err := tx.QueryRow(ctx, `SELECT name, short_desc, story, tags::text, data::text, icon_url, icon_path, img_url, img_path,
			player_character_id FROM character_application WHERE id = $1`, application).
		Scan(&name, &shortDesc, &story, &tags, &data, &icon, &iconPath, &img, &imgPath, &character)
	if err != nil {
		return uuid.Nil, err
	}
	characterTags, characterData := jsonText(pyTagList(tags, applicationCharacterTag)), pyTruthyJSON(data)
	if character != nil {
		var linked *bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM character_scenario WHERE character_id = $1)
			FROM player_character WHERE id = $1`, *character).Scan(&linked)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			character = nil
		case err != nil:
			return uuid.Nil, err
		case *linked:
			return *character, nil
		default:
			_, err := tx.Exec(ctx, `UPDATE player_character SET name = $2, short_desc = $3, story = $4, tags = $5::json,
				data = $6::json, icon_url = $7, icon_path = $8, img_url = $9, img_path = $10 WHERE id = $1`,
				*character, name, shortDesc, story, characterTags, characterData, icon, iconPath, img, imgPath)
			return *character, err
		}
	}
	id := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO player_character (id, name, short_desc, story, tags, data, icon_url, icon_path,
		img_url, img_path) VALUES ($1, $2, $3, $4, $5::json, $6::json, $7, $8, $9, $10)`,
		id, name, shortDesc, story, characterTags, characterData, icon, iconPath, img, imgPath); err != nil {
		return uuid.Nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE character_application SET player_character_id = $2 WHERE id = $1`, application, id)
	return id, err
}

// grantToApplicationCharacter — копия предмета в основной контейнер персонажа заявки. Предмет уже
// у этого персонажа (повторная выдача при одобрении) — ничего не делает. Возвращает предмет стопки.
func grantToApplicationCharacter(ctx context.Context, tx pgx.Tx, application, item uuid.UUID) (uuid.UUID, error) {
	character, err := syncApplicationCharacter(ctx, tx, application)
	if err != nil {
		return uuid.Nil, err
	}
	var tags *string
	if err := tx.QueryRow(ctx, `SELECT tags::text FROM game_item WHERE id = $1`, item).Scan(&tags); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, errNoItem
		}
		return uuid.Nil, err
	}
	current, err := linkOf(ctx, tx, item)
	if err != nil {
		return uuid.Nil, err
	}
	if current != nil {
		var owner *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT character_id FROM inventory WHERE id = $1`, current.inventory).Scan(&owner)
		if err == nil && owner != nil && *owner == character {
			return item, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, err
		}
	}
	copyID := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO game_item (id, name, description_for_master, description_for_players, tags, data,
			icon_url, img_url, quest_html_mark, scenario_id, copied_from)
		SELECT $2, name, description_for_master, description_for_players, $3::json,
			CASE WHEN data IS NULL OR data::text IN ('null', '{}', '[]', '""', '0', 'false') THEN '{}'::json ELSE data END,
			icon_url, img_url, quest_html_mark, NULL, id FROM game_item WHERE id = $1`,
		item, copyID, jsonText(pyTagList(tags, boundItemTag))); err != nil {
		return uuid.Nil, err
	}
	container, err := defaultContainer(ctx, tx, nil, "character_id", character)
	if err != nil {
		return uuid.Nil, err
	}
	one, worn := 1, false
	return placeItem(ctx, tx, copyID, container, &one, &worn)
}

func (s *Server) grantApplicationItem(w http.ResponseWriter, r *http.Request) {
	u, id, release, err := s.queuedApplication(w, r)
	defer release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("item_id")
	item := b.UUID("item_id")
	if b.Has("item_id") && isNull(b.fields["item_id"]) {
		b.bad("item_id", "uuid_type", "UUID input should be a string, bytes or UUID object")
	}
	request, comment := b.UUID("item_request_id"), b.Str("master_comment", true)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.visibleTo(ctx, id, u.ID); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	granted := uuid.New()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		placed, err := grantToApplicationCharacter(ctx, tx, id, *item)
		if err != nil {
			return struct{}{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO character_application_item (id, application_id, item_id, item_request_id,
			master_comment, granted_at, granted_by_id) VALUES ($1, $2, $3, $4, $5, now(), $6)`,
			granted, id, placed, request, comment, u.ID)
		return struct{}{}, err
	})
	if errors.Is(err, errNoItem) {
		err = fmt.Errorf("выдача по заявке %s: %w", id, err) // у Python здесь ValueError и 500
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	a, err := s.application(ctx, id, nil)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for _, g := range a.GrantedItems {
		if g.ID == granted {
			write(w, http.StatusCreated, g)
			return
		}
	}
	s.answer(w, r, nil, errors.New("выданный предмет пропал"))
}

func (s *Server) revokeApplicationItem(w http.ResponseWriter, r *http.Request) {
	u, id, release, err := s.queuedApplication(w, r)
	defer release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	grantedID, err := PathID(r, "granted_item_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.visibleTo(ctx, id, u.ID); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		var item uuid.UUID
		err := tx.QueryRow(ctx, `DELETE FROM character_application_item WHERE id = $1 AND application_id = $2 RETURNING item_id`,
			grantedID, id).Scan(&item)
		if errors.Is(err, pgx.ErrNoRows) {
			return struct{}{}, failure{status: http.StatusNotFound, detail: "Выданный предмет не найден"}
		}
		if err != nil {
			return struct{}{}, err
		}
		// Выданный предмет — копия для персонажа: забираем её из инвентаря, а из стопки — одну.
		var copied *uuid.UUID
		var tags *string
		err = tx.QueryRow(ctx, `SELECT copied_from, tags::text FROM game_item WHERE id = $1`, item).Scan(&copied, &tags)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (copied == nil || !slices.Contains(jsonList(tags), any(boundItemTag)))) {
			return struct{}{}, nil
		}
		if err != nil {
			return struct{}{}, err
		}
		link, err := linkOf(ctx, tx, item)
		if err != nil {
			return struct{}{}, err
		}
		if link != nil && link.qty > 1 {
			_, err := tx.Exec(ctx, `UPDATE inventory_item SET qty = qty - 1 WHERE id = $1`, link.id)
			return struct{}{}, err
		}
		if err := releaseItem(ctx, tx, item); err != nil {
			return struct{}{}, err
		}
		_, err = tx.Exec(ctx, `DELETE FROM game_item WHERE id = $1`, item)
		return struct{}{}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) approveApplication(w http.ResponseWriter, r *http.Request) {
	u, id, release, err := s.queuedApplication(w, r)
	defer release()
	var a applicationOut
	if err == nil {
		a, err = s.visibleTo(r.Context(), id, u.ID)
	}
	if err == nil && a.Status == "approved" {
		err = badRequest("Заявка уже одобрена")
	}
	if err == nil && a.Status == "rejected" {
		err = badRequest("Отклонённую заявку нельзя одобрить")
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx, `INSERT INTO application_review (id, application_id, author_id, status_set_to, comment,
				is_player_note, created_at) VALUES ($1, $2, $3, 'approved', 'Заявка одобрена. Персонаж создан.', false, now())`,
			uuid.New(), a.ID, u.ID); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE character_application SET status = 'approved', updated_at = now() WHERE id = $1`,
			a.ID); err != nil {
			return struct{}{}, err
		}
		if _, err := syncApplicationCharacter(ctx, tx, a.ID); err != nil {
			return struct{}{}, err
		}
		for _, g := range a.GrantedItems {
			if _, err := grantToApplicationCharacter(ctx, tx, a.ID, g.ItemID); err != nil && !errors.Is(err, errNoItem) {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.visibleTo(ctx, a.ID, u.ID)
	s.answer(w, r, out, err)
}

// masterEditApplication — мастер правит содержимое заявки в любом статусе (ApplicationUpdatePayload
// в поле формы data и необязательные файлы). Присланные непустые поля пишутся, картинка — файл или адрес.
// Кривой data у Python роняет ручку в 500, здесь это 422.
func (s *Server) masterEditApplication(w http.ResponseWriter, r *http.Request) {
	u, id, release, err := s.queuedApplication(w, r)
	defer release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	form, err := readCardForm(r, "icon_file", "img_file")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.visibleTo(ctx, id, u.ID); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := form.body()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("name")
	set := map[string]any{}
	for _, f := range []string{"name", "short_desc", "story", "rule_id_str", "player_comment", "items_wish"} {
		if v := b.Str(f, f != "name"); v != nil {
			set[f] = *v
		}
	}
	icon, img := b.URL("icon_url"), b.URL("img_url")
	if tags := b.Strs("tags"); tags != nil {
		set["tags"] = jsonText(tags)
	}
	if raw, ok := b.fields["data"]; ok && !isNull(raw) {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			b.bad("data", "dict_type", "Input should be a valid dictionary")
		} else {
			set["data"] = string(raw)
		}
	} else if ok {
		b.bad("data", "dict_type", "Input should be a valid dictionary")
	}
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if icon, err = s.image(form, "icon_file", "application/icon", id, icon); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if img, err = s.image(form, "img_file", "application/img", id, img); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if icon != nil {
		set["icon_url"] = *icon
	}
	if img != nil {
		set["img_url"] = *img
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		sql, args := `UPDATE character_application SET updated_at = now()`, []any{id}
		for _, col := range []string{"name", "short_desc", "story", "rule_id_str", "player_comment", "items_wish", "tags",
			"data", "icon_url", "img_url"} {
			v, ok := set[col]
			if !ok {
				continue
			}
			args = append(args, v)
			cast := ""
			if col == "tags" || col == "data" {
				cast = "::json"
			}
			sql += fmt.Sprintf(", %s = $%d%s", col, len(args), cast)
		}
		if _, err := tx.Exec(ctx, sql+` WHERE id = $1`, args...); err != nil {
			return struct{}{}, err
		}
		_, err := syncApplicationCharacter(ctx, tx, id)
		return struct{}{}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.visibleTo(ctx, id, u.ID)
	s.answer(w, r, out, err)
}

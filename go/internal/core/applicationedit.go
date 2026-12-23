package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Правка заявки игроком и фото персонажа — PUT /applications/{id}, /applications/{id}/photos и
// /applications/by-character/{id}/photos (app/routes/applications.py). Новое фото расходится по
// заявке, персонажу и его копиям, снимкам игроков, открытым лобби и идущим играм.

func (s *Server) applicationEditRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /applications/{application_id}", s.updateApplication)
	mux.HandleFunc("PUT /applications/{application_id}/photos", s.applicationPhotos)
	// PUT /applications/by-character/{id}/photos разбирает applicationRoutes.
}

// characterScenarios — где есть персонаж: сам и его копии (scenarios_of_character).
func (s *Server) characterScenarios(ctx context.Context, character uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT cs.scenario_id FROM character_scenario cs
		JOIN player_character pc ON pc.id = cs.character_id
		WHERE pc.id = $1 OR pc.source_entity_id = $1 OR pc.copied_from = $1`, character)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// queuedOwn — человек, id из пути и очередь идущих игр с этим персонажем. Кривой id Python
// разбирает дважды, в очереди и в ручке.
func (s *Server) queuedOwn(w http.ResponseWriter, r *http.Request, param string,
	scenarios func(context.Context, uuid.UUID) ([]uuid.UUID, error)) (User, uuid.UUID, func(), error) {
	noop := func() {}
	u, err := s.Who(w, r)
	if err != nil {
		return u, uuid.Nil, noop, err
	}
	id, err := PathID(r, param)
	if err != nil {
		var f failure
		if errors.As(err, &f) && len(f.problems) > 0 {
			f.problems = append([]problem{f.problems[0]}, f.problems...)
			err = f
		}
		return u, id, noop, err
	}
	list, err := scenarios(r.Context(), id)
	if err != nil {
		return u, id, noop, err
	}
	release, err := s.LiveQueue(r.Context(), list...)
	return u, id, release, err
}

// applicationEdits — ApplicationUpdatePayload: присланные непустые поля, кроме картинок.
func applicationEdits(b *Body) (set map[string]any, icon, img *string) {
	b.Required("name")
	set = map[string]any{}
	for _, f := range []string{"name", "short_desc", "story", "rule_id_str", "player_comment", "items_wish"} {
		if v := b.Str(f, f != "name"); v != nil {
			set[f] = *v
		}
	}
	icon, img = b.URL("icon_url"), b.URL("img_url")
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
	return set, icon, img
}

// writeApplication — UPDATE заявки присланными полями.
func writeApplication(ctx context.Context, tx pgx.Tx, id uuid.UUID, set map[string]any) error {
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
	_, err := tx.Exec(ctx, sql+` WHERE id = $1`, args...)
	return err
}

type ownApplication struct {
	status    string
	character *uuid.UUID
	icon, img *string
}

func (s *Server) ownApplicationRow(ctx context.Context, q querier, id, user uuid.UUID) (ownApplication, error) {
	var a ownApplication
	err := q.QueryRow(ctx, `SELECT status::text, player_character_id, icon_url, img_url FROM character_application
		WHERE id = $1 AND user_id = $2`, id, user).Scan(&a.status, &a.character, &a.icon, &a.img)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, failure{status: http.StatusNotFound, detail: "Заявка не найдена"}
	}
	return a, err
}

func (s *Server) updateApplication(w http.ResponseWriter, r *http.Request) {
	u, id, release, err := s.queuedOwn(w, r, "application_id", s.applicationScenarios)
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
	own, err := s.ownApplicationRow(ctx, s.DB, id, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if own.status != "draft" && own.status != "needs_changes" {
		s.answer(w, r, nil, badRequest("Нельзя редактировать заявку в статусе «ApplicationStatus."+own.status+"»"))
		return
	}
	// Кривой data у Python роняет ручку в 500, здесь это 422.
	b, err := form.body()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	set, icon, img := applicationEdits(b)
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
	} else {
		icon = own.icon
	}
	if img != nil {
		set["img_url"] = *img
	} else {
		img = own.img
	}
	icon, img = nonBlank(icon), nonBlank(img)
	photos, err := inTx(ctx, s, func(tx pgx.Tx) (photoSpread, error) {
		if err := writeApplication(ctx, tx, id, set); err != nil {
			return photoSpread{}, err
		}
		character, err := syncApplicationCharacter(ctx, tx, id)
		if err != nil {
			return photoSpread{}, err
		}
		return spreadPhotos(ctx, tx, icon, img, &character, &id)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.afterPhotos(ctx, photos, icon, img)
	out, err := s.application(ctx, id, &u.ID)
	s.answer(w, r, out, err)
}

// photoForm — data: str = Form("{}") и файлы.
type photoInput struct {
	icon, img           *string
	clearIcon, clearImg bool
}

func readPhotos(r *http.Request) (cardForm, photoInput, error) {
	var in photoInput
	form, err := readCardForm(r, "icon_file", "img_file")
	var f failure
	if errors.As(err, &f) && len(f.problems) == 1 && f.problems[0].Type == "missing" {
		form.data, err = "{}", nil
	}
	if err != nil {
		return form, in, err
	}
	if form.data == "" {
		form.data = "{}"
	}
	b, err := form.body()
	if err != nil {
		return form, in, err
	}
	in.icon, in.img = b.Str("icon_url", true), b.Str("img_url", true)
	in.clearIcon, in.clearImg = b.Bool("clear_icon", false), b.Bool("clear_img", false)
	return form, in, b.Err()
}

// nextPhoto — загрузка файла важнее ссылки, пустой патч поле не трогает.
func (s *Server) nextPhoto(form cardForm, file, folder string, owner uuid.UUID, current, url *string, clear bool) (*string, error) {
	if form.files[file] != nil {
		return s.image(form, file, folder, owner, nil)
	}
	if clear {
		return nil, nil
	}
	if url != nil && *url != "" {
		return url, nil
	}
	return current, nil
}

func nonBlank(v *string) *string {
	if v == nil || *v == "" {
		return nil
	}
	return v
}

func (s *Server) applicationPhotos(w http.ResponseWriter, r *http.Request) {
	u, id, release, err := s.queuedOwn(w, r, "application_id", s.applicationScenarios)
	defer release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	own, err := s.ownApplicationRow(ctx, s.DB, id, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	form, in, err := readPhotos(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	icon, err := s.nextPhoto(form, "icon_file", "application/icon", id, nonBlank(own.icon), in.icon, in.clearIcon)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	img, err := s.nextPhoto(form, "img_file", "application/img", id, nonBlank(own.img), in.img, in.clearImg)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	photos, err := inTx(ctx, s, func(tx pgx.Tx) (photoSpread, error) {
		if _, err := tx.Exec(ctx, `UPDATE character_application SET updated_at = now() WHERE id = $1`, id); err != nil {
			return photoSpread{}, err
		}
		return spreadPhotos(ctx, tx, icon, img, own.character, &id)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.afterPhotos(ctx, photos, icon, img)
	out, err := s.application(ctx, id, &u.ID)
	s.answer(w, r, out, err)
}

func (s *Server) characterPhotos(w http.ResponseWriter, r *http.Request) {
	u, id, release, err := s.queuedOwn(w, r, "character_id", s.characterScenarios)
	defer release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	var source, copied, bound *uuid.UUID
	var cIcon, cImg *string
	err = s.DB.QueryRow(ctx, `SELECT source_entity_id, copied_from, bound_user_id, icon_url, img_url
		FROM player_character WHERE id = $1`, id).Scan(&source, &copied, &bound, &cIcon, &cImg)
	if errors.Is(err, pgx.ErrNoRows) {
		err = failure{status: http.StatusNotFound, detail: "Персонаж не найден"}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sources := []uuid.UUID{id}
	for _, v := range []*uuid.UUID{source, copied} {
		if v != nil {
			sources = append(sources, *v)
		}
	}
	var app *uuid.UUID
	var appCharacter *uuid.UUID
	var aIcon, aImg *string
	var appID uuid.UUID
	err = s.DB.QueryRow(ctx, `SELECT id, player_character_id, icon_url, img_url FROM character_application
		WHERE user_id = $1 AND player_character_id = ANY($2) ORDER BY ctid LIMIT 1`, u.ID, sources).
		Scan(&appID, &appCharacter, &aIcon, &aImg)
	switch {
	case err == nil:
		app = &appID
	case !errors.Is(err, pgx.ErrNoRows):
		s.answer(w, r, nil, err)
		return
	}
	if app == nil && (bound == nil || *bound != u.ID) {
		s.answer(w, r, nil, failure{status: http.StatusForbidden, detail: "Менять фото можно только у своего персонажа"})
		return
	}
	form, in, err := readPhotos(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	owner, currentIcon, currentImg := id, nonBlank(cIcon), nonBlank(cImg)
	if app != nil {
		owner = *app
		if nonBlank(aIcon) != nil {
			currentIcon = aIcon
		}
		if nonBlank(aImg) != nil {
			currentImg = aImg
		}
	}
	icon, err := s.nextPhoto(form, "icon_file", "application/icon", owner, currentIcon, in.icon, in.clearIcon)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	img, err := s.nextPhoto(form, "img_file", "application/img", owner, currentImg, in.img, in.clearImg)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	spreadFrom := id
	switch {
	case app != nil && appCharacter != nil:
		spreadFrom = *appCharacter
	case source != nil:
		spreadFrom = *source
	}
	photos, err := inTx(ctx, s, func(tx pgx.Tx) (photoSpread, error) {
		if app != nil {
			if _, err := tx.Exec(ctx, `UPDATE character_application SET updated_at = now() WHERE id = $1`, *app); err != nil {
				return photoSpread{}, err
			}
		}
		return spreadPhotos(ctx, tx, icon, img, &spreadFrom, app)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.afterPhotos(ctx, photos, icon, img)
	write(w, http.StatusOK, map[string]*string{"icon_url": icon, "img_url": img})
}

// photoSpread — что задело новое фото: id для лобби и запущенные сценарии для идущих игр.
type photoSpread struct {
	ids       map[string]bool
	scenarios []uuid.UUID
}

// spreadPhotos пишет иконку и портрет в заявку, исходного персонажа, его копии и снимки игроков
// (propagate_character_photos). Лобби и игры оповещает afterPhotos — после коммита.
func spreadPhotos(ctx context.Context, tx pgx.Tx, icon, img *string, source, application *uuid.UUID) (photoSpread, error) {
	out := photoSpread{ids: map[string]bool{}}
	if application != nil {
		var character *uuid.UUID
		if err := tx.QueryRow(ctx, `UPDATE character_application SET icon_url = $2, img_url = $3 WHERE id = $1
			RETURNING player_character_id`, *application, icon, img).Scan(&character); err != nil {
			return out, err
		}
		out.ids[application.String()] = true
		if character != nil {
			out.ids[character.String()] = true
		}
		if source == nil {
			source = character
		}
	}
	if source == nil {
		return out, nil
	}
	out.ids[source.String()] = true
	rows, err := tx.Query(ctx, `UPDATE player_character SET icon_url = $2, img_url = $3
		WHERE id = $1 OR source_entity_id = $1 OR copied_from = $1 RETURNING id, source_entity_id, copied_from`,
		*source, icon, img)
	if err != nil {
		return out, err
	}
	type row struct{ id, source, copied *uuid.UUID }
	changed, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.id, &x.source, &x.copied)
		return x, err
	})
	if err != nil {
		return out, err
	}
	ids := make([]uuid.UUID, 0, len(changed))
	for _, x := range changed {
		ids = append(ids, *x.id)
		for _, v := range []*uuid.UUID{x.id, x.source, x.copied} {
			if v != nil {
				out.ids[v.String()] = true
			}
		}
		if err := touchHero(ctx, tx, *x.id); err != nil {
			return out, err
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	srows, err := tx.Query(ctx, `SELECT DISTINCT cs.scenario_id FROM character_scenario cs JOIN scenario s ON s.id = cs.scenario_id
		WHERE cs.character_id = ANY($1) AND coalesce(s.is_session_snapshot, false)`, ids)
	if err != nil {
		return out, err
	}
	if out.scenarios, err = pgx.CollectRows(srows, pgx.RowTo[uuid.UUID]); err != nil {
		return out, err
	}
	// Снимок персонажа у игрока сыгранной игры тоже показывает фото.
	prows, err := tx.Query(ctx, `SELECT id, character_snapshot::text FROM player WHERE character_id = ANY($1)`, ids)
	if err != nil {
		return out, err
	}
	type snap struct {
		id   uuid.UUID
		text *string
	}
	snaps, err := pgx.CollectRows(prows, func(r pgx.CollectableRow) (snap, error) {
		var x snap
		err := r.Scan(&x.id, &x.text)
		return x, err
	})
	if err != nil {
		return out, err
	}
	for _, x := range snaps {
		doc := parseOrdered(x.text)
		if doc == nil {
			doc = ordered{}
		}
		raw, _ := json.Marshal(doc.set("icon_url", icon).set("img_url", img))
		if _, err := tx.Exec(ctx, `UPDATE player SET character_snapshot = $2::json WHERE id = $1`, x.id, string(raw)); err != nil {
			return out, err
		}
	}
	return out, nil
}

// afterPhotos — открытые лобби держат персонажей в Redis: без подмены фото видно только после
// перезахода. Идущим играм на копиях — сигнал, что персонажи поменялись.
func (s *Server) afterPhotos(ctx context.Context, p photoSpread, icon, img *string) {
	if err := s.refreshLobbyPhotos(ctx, p.ids, icon, img); err != nil {
		s.Log.Warn("не удалось обновить фото персонажа в открытых лобби", "err", err)
	}
	for _, scenario := range p.scenarios {
		s.Changed(ctx, scenario, []string{"characters"}, nil)
	}
}

func photoMatches(item ordered, ids map[string]bool) bool {
	for _, key := range []string{"id", "source_entity_id", "copied_from", "application_id"} {
		var v any
		if json.Unmarshal(item.get(key), &v) == nil && anyTruthy(v) && ids[anyStr(v)] {
			return true
		}
	}
	return false
}

func (s *Server) refreshLobbyPhotos(ctx context.Context, ids map[string]bool, icon, img *string) error {
	if len(ids) == 0 {
		return nil
	}
	iter := s.Redis.Scan(ctx, 0, lobbyPrefix+":*", 0).Iterator()
	for iter.Next(ctx) {
		id := strings.TrimPrefix(iter.Val(), lobbyPrefix+":")
		changed, err := s.lobbyPhotos(ctx, id, ids, icon, img)
		if err != nil {
			return err
		}
		if changed {
			if err := s.broadcastLobby(ctx, id); err != nil {
				return err
			}
		}
	}
	return iter.Err()
}

func (s *Server) lobbyPhotos(ctx context.Context, id string, ids map[string]bool, icon, img *string) (bool, error) {
	unlock := lockLobby(id)
	defer unlock()
	doc, err := s.lobbyDoc(ctx, id)
	if err != nil || doc == nil {
		return false, nil
	}
	changed := false
	for _, field := range []string{"characters", "imported_characters"} {
		items := objects(doc.get(field))
		hit := false
		for i, it := range items {
			if photoMatches(it, ids) {
				items[i], hit = it.set("icon_url", icon).set("img_url", img), true
			}
		}
		if hit {
			if err := s.setLobbyList(ctx, id, field, items); err != nil {
				return false, err
			}
			changed = true
		}
	}
	players := objects(doc.get("players"))
	hit := false
	for i, p := range players {
		nested := p.get("character")
		text := string(nested)
		character := parseOrdered(&text)
		if character != nil && photoMatches(character, ids) {
			raw, _ := json.Marshal(character.set("icon_url", icon).set("img_url", img))
			players[i], hit = p.with("character", raw), true
		}
	}
	if hit {
		if err := s.setLobbyList(ctx, id, "players", players); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

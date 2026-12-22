package core

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Персонажи сценария — /scenarios/{id}/characters (app/routes/characters.py).
// Персонаж связан со сценарием строкой character_scenario и может состоять в нескольких.

type characterOut struct {
	Name           string         `json:"name"`
	ShortDesc      *string        `json:"short_desc"`
	Story          *string        `json:"story"`
	IconURL        *string        `json:"icon_url"`
	ImgURL         *string        `json:"img_url"`
	Tags           []string       `json:"tags"`
	LocationID     *uuid.UUID     `json:"location_id"`
	BoundUserID    *uuid.UUID     `json:"bound_user_id"`
	CardVersion    *string        `json:"card_version"`
	ID             uuid.UUID      `json:"id"`
	ApplicationID  *uuid.UUID     `json:"application_id"`
	SourceEntityID *uuid.UUID     `json:"source_entity_id"`
	CopiedFrom     *uuid.UUID     `json:"copied_from"`
	Data           map[string]any `json:"data"`
	OwnedItems     []itemOut      `json:"owned_items"`
	Containers     []containerOut `json:"containers"`
}

type characterListItem struct {
	Name          string     `json:"name"`
	ShortDesc     *string    `json:"short_desc"`
	Story         *string    `json:"story"`
	IconURL       *string    `json:"icon_url"`
	ImgURL        *string    `json:"img_url"`
	Tags          []string   `json:"tags"`
	LocationID    *uuid.UUID `json:"location_id"`
	BoundUserID   *uuid.UUID `json:"bound_user_id"`
	ID            uuid.UUID  `json:"id"`
	ApplicationID *uuid.UUID `json:"application_id"`
}

const inScenarioHero = `id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $2)`

var characterNotFound = failure{status: http.StatusNotFound, detail: "Персонаж не найден"}

func (s *Server) character(ctx context.Context, q querier, scenario, id uuid.UUID) (characterOut, error) {
	return s.characterIn(ctx, q, inScenarioHero, scenario, id, characterNotFound)
}

// characterIn — персонаж в границах scope (условие на $2).
func (s *Server) characterIn(ctx context.Context, q querier, where string, scope, id uuid.UUID, notFound error) (characterOut, error) {
	var c characterOut
	var data *string
	err := q.QueryRow(ctx, `SELECT id, name, short_desc, story, icon_url, img_url, tags, location_id, bound_user_id,
		source_entity_id, copied_from, data::text FROM player_character WHERE id = $1 AND `+where, id, scope).
		Scan(&c.ID, &c.Name, &c.ShortDesc, &c.Story, &c.IconURL, &c.ImgURL, &c.Tags, &c.LocationID, &c.BoundUserID,
			&c.SourceEntityID, &c.CopiedFrom, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, notFound
	}
	if err != nil {
		return c, err
	}
	c.IconURL, c.ImgURL = httpURL(c.IconURL), httpURL(c.ImgURL)
	c.Data = jsonObject(data)
	if c.Containers, err = ownerContainers(ctx, q, "character_id", id); err != nil {
		return c, err
	}
	if c.Containers == nil {
		c.Containers = []containerOut{}
	}
	c.OwnedItems, err = ownedItems(ctx, q, "character_id", id, c.Containers)
	return c, err
}

func (c characterOut) stamp() (characterOut, error) {
	c.CardVersion = nil
	v, err := fingerprint(c)
	c.CardVersion = &v
	return c, err
}

// touchHero — правка персонажа отмечает все сценарии, где он есть.
func touchHero(ctx context.Context, tx pgx.Tx, hero uuid.UUID) error {
	var ids []uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(scenario_id), '{}') FROM character_scenario WHERE character_id = $1`,
		hero).Scan(&ids); err != nil {
		return err
	}
	return TouchEdited(ctx, tx, ids...)
}

func (s *Server) characterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /scenarios/{scenario_id}/characters/validate", s.validateRoute("character"))
	mux.HandleFunc("GET /scenarios/{scenario_id}/characters", s.listCharacters)
	mux.HandleFunc("GET /scenarios/{scenario_id}/characters/{character_id}", s.getCharacter)
	mux.HandleFunc("POST /scenarios/{scenario_id}/characters", s.createCharacter)
	mux.HandleFunc("PUT /scenarios/{scenario_id}/characters/{character_id}", s.updateCharacter)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/characters/{character_id}", s.deleteCharacter)
}

func (s *Server) listCharacters(w http.ResponseWriter, r *http.Request) {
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
	rows, err := s.DB.Query(r.Context(), `SELECT id, name, short_desc, story, icon_url, img_url, tags, location_id,
		bound_user_id FROM player_character WHERE id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)
		ORDER BY name OFFSET $2 LIMIT $3`, sc.ID, skip, limit)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (characterListItem, error) {
		var c characterListItem
		err := r.Scan(&c.ID, &c.Name, &c.ShortDesc, &c.Story, &c.IconURL, &c.ImgURL, &c.Tags, &c.LocationID, &c.BoundUserID)
		c.IconURL, c.ImgURL = httpURL(c.IconURL), httpURL(c.ImgURL)
		return c, err
	})
	if out == nil {
		out = []characterListItem{}
	}
	s.answer(w, r, out, err)
}

func (s *Server) getCharacter(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "character_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	c, err := s.character(r.Context(), s.DB, sc.ID, id)
	if err == nil {
		c, err = c.stamp()
	}
	s.answer(w, r, c, err)
}

type characterInput struct {
	cardFields
	shortDesc, story *string
	location, bound  *uuid.UUID
	owned            []ownedLink
	form             cardForm
}

func readCharacter(r *http.Request) (characterInput, error) {
	form, err := readCardForm(r, "icon_file", "img_file")
	if err != nil {
		return characterInput{}, err
	}
	b, err := form.body()
	if err != nil {
		return characterInput{}, err
	}
	in := characterInput{cardFields: readCardFields(b), form: form}
	in.shortDesc, in.story = b.Str("short_desc", true), b.Str("story", true)
	in.location, in.bound = b.UUID("location_id"), b.UUID("bound_user_id")
	in.owned = readOwnedLinks(b, "owned_items")
	return in, b.Err()
}

func (s *Server) createCharacter(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readCharacter(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	res, err := s.check(ctx, e.Scenario, "character", in.cardFields)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !res.OK && !in.Force {
		s.answer(w, r, withObject(res, "character", nil), nil)
		return
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (characterOut, error) {
		id := uuid.New()
		tags, err := NewTags(ctx, tx, r, e.Scenario.ID, res.Result.Tags)
		if err != nil {
			return characterOut{}, err
		}
		icon, err := s.image(in.form, "icon_file", "character/icon", id, in.IconURL)
		if err != nil {
			return characterOut{}, err
		}
		img, err := s.image(in.form, "img_file", "character/img", id, in.ImgURL)
		if err != nil {
			return characterOut{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO player_character (id, name, short_desc, story, icon_url, img_url,
			location_id, bound_user_id, data, tags) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			id, in.Name, in.shortDesc, in.story, icon, img, in.location, in.bound, jsonText(res.Result.Data),
			jsonOrNull(tags)); err != nil {
			return characterOut{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO character_scenario (character_id, scenario_id, origin)
			VALUES ($1, $2, 'native')`, id, e.Scenario.ID); err != nil {
			return characterOut{}, err
		}
		if err := applyOwnership(ctx, tx, e.Scenario.ID, "character_id", id, in.owned); err != nil {
			return characterOut{}, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return characterOut{}, err
		}
		return s.character(ctx, tx, e.Scenario.ID, id)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"characters"}, nil)
	s.answer(w, r, withObject(res, "character", out), nil)
}

func (s *Server) updateCharacter(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "character_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.character(ctx, s.DB, e.Scenario.ID, id); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readCharacter(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var res upsertResult
	out, err := inTx(ctx, s, func(tx pgx.Tx) (*characterOut, error) {
		cur, err := s.character(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return nil, err
		}
		if err := checkCard(cur, in.CardVersion); err != nil {
			return nil, err
		}
		if res, err = s.check(ctx, e.Scenario, "character", in.cardFields); err != nil {
			return nil, err
		}
		if !res.OK && !in.Force {
			return nil, nil
		}
		// Прислали не null — меняется (exclude_none), картинки берутся из карточки как есть.
		next := cur
		next.Name = in.Name
		for _, f := range []struct {
			sent *string
			dst  **string
		}{{in.shortDesc, &next.ShortDesc}, {in.story, &next.Story}} {
			if f.sent != nil {
				*f.dst = f.sent
			}
		}
		if in.location != nil {
			next.LocationID = in.location
		}
		if in.bound != nil {
			next.BoundUserID = in.bound
		}
		icon, err := s.image(in.form, "icon_file", "character/icon", id, in.IconURL)
		if err != nil {
			return nil, err
		}
		img, err := s.image(in.form, "img_file", "character/img", id, in.ImgURL)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE player_character SET name = $2, short_desc = $3, story = $4, icon_url = $5,
			img_url = $6, location_id = $7, bound_user_id = $8, data = $9, tags = $10 WHERE id = $1`,
			id, next.Name, next.ShortDesc, next.Story, icon, img, next.LocationID, next.BoundUserID,
			jsonText(res.Result.Data), jsonText(res.Result.Tags)); err != nil {
			return nil, err
		}
		if err := applyOwnership(ctx, tx, e.Scenario.ID, "character_id", id, in.owned); err != nil {
			return nil, err
		}
		if err := touchHero(ctx, tx, id); err != nil {
			return nil, err
		}
		fresh, err := s.character(ctx, tx, e.Scenario.ID, id)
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
		s.answer(w, r, withObject(res, "character", nil), nil)
		return
	}
	s.notify(ctx, e.Scenario, []string{"characters"}, nil)
	s.answer(w, r, withObject(res, "character", out), nil)
}

func (s *Server) deleteCharacter(w http.ResponseWriter, r *http.Request) {
	// В идущей игре нельзя удалить персонажа, за которого играют, а это знает только стол на Python.
	if sc, err := s.scenarioFromPath(r); err == nil && sc.IsSnapshot {
		s.toPython(w, r)
		return
	}
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "character_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		cur, err := s.character(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return struct{}{}, err
		}
		if err := launchedDeletable(e.Scenario, cur.SourceEntityID); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM character_scenario WHERE character_id = $1 AND scenario_id = $2`,
			id, e.Scenario.ID); err != nil {
			return struct{}{}, err
		}
		// Сам персонаж уходит, только если он больше нигде не состоит и на него не ссылается заявка.
		if _, err := tx.Exec(ctx, `DELETE FROM player_character WHERE id = $1
			AND NOT EXISTS (SELECT 1 FROM character_scenario WHERE character_id = $1)
			AND NOT EXISTS (SELECT 1 FROM character_application WHERE player_character_id = $1)`, id); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, TouchEdited(ctx, tx, e.Scenario.ID)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"characters"}, &id)
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

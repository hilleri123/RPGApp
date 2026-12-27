package core

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Узлы сюжета — /scenarios/{id}/story_beats (app/routes/story_beat.py).
//
// Как у Python: теги из карточки не сохраняются (новый узел получает только теги игры и рабочие),
// а location_ids и npc_ids связи пишут, но в ответе всегда пусты — у модели таких полей нет.

type storyBeatBase struct {
	Name              string      `json:"name"`
	Tags              []string    `json:"tags"`
	OrderNum          int         `json:"order_num"`
	TextForMaster     *string     `json:"text_for_master"`
	TextForPlayers    *string     `json:"text_for_players"`
	ImgURL            *string     `json:"img_url"`
	ParentStoryBeatID *uuid.UUID  `json:"parent_story_beat_id"`
	LocationIDs       []uuid.UUID `json:"location_ids"`
	NPCIDs            []uuid.UUID `json:"npc_ids"`
	ID                uuid.UUID   `json:"id"`
}

type storyBeatOut struct {
	storyBeatBase
	SourceEntityID *uuid.UUID    `json:"source_entity_id"`
	SceneExposures []exposureOut `json:"scene_exposures"`
}

type storyBeatListItem struct {
	storyBeatBase
	SceneExposures []exposurePreview `json:"scene_exposures"`
}

var storyBeatNotFound = failure{status: http.StatusNotFound, detail: "StoryBeat not found"}

const storyBeatColumns = `id, name, tags, order_num, text_for_master, text_for_players, img_url, parent_story_beat_id`

func scanStoryBeat(row pgx.Row, extra ...any) (storyBeatBase, error) {
	b := storyBeatBase{LocationIDs: []uuid.UUID{}, NPCIDs: []uuid.UUID{}}
	err := row.Scan(append([]any{&b.ID, &b.Name, &b.Tags, &b.OrderNum, &b.TextForMaster, &b.TextForPlayers,
		&b.ImgURL, &b.ParentStoryBeatID}, extra...)...)
	b.ImgURL = httpURL(b.ImgURL)
	return b, err
}

func (s *Server) storyBeat(ctx context.Context, q querier, scenario, id uuid.UUID) (storyBeatOut, error) {
	var out storyBeatOut
	base, err := scanStoryBeat(q.QueryRow(ctx, `SELECT `+storyBeatColumns+`, source_entity_id FROM story_beat
		WHERE id = $1 AND scenario_id = $2`, id, scenario), &out.SourceEntityID)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, storyBeatNotFound
	}
	if err != nil {
		return out, err
	}
	out.storyBeatBase = base
	exposures, err := exposuresOf(ctx, q, "story_beat_id", []uuid.UUID{id})
	out.SceneExposures = orEmpty(exposures[id])
	return out, err
}

func (s *Server) storyBeatRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /scenarios/{scenario_id}/story_beats/validate", s.validateStoryBeat)
	mux.HandleFunc("GET /scenarios/{scenario_id}/story_beats", s.listStoryBeats)
	mux.HandleFunc("GET /scenarios/{scenario_id}/story_beats/{story_beat_id}", s.getStoryBeat)
	mux.HandleFunc("POST /scenarios/{scenario_id}/story_beats", s.createStoryBeat)
	mux.HandleFunc("PUT /scenarios/{scenario_id}/story_beats/{story_beat_id}", s.updateStoryBeat)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/story_beats/{story_beat_id}", s.deleteStoryBeat)
}

func (s *Server) listStoryBeats(w http.ResponseWriter, r *http.Request) {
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
	rows, err := s.DB.Query(ctx, `SELECT `+storyBeatColumns+` FROM story_beat WHERE scenario_id = $1
		ORDER BY order_num OFFSET $2 LIMIT $3`, sc.ID, skip, limit)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (storyBeatListItem, error) {
		b, err := scanStoryBeat(r)
		return storyBeatListItem{storyBeatBase: b}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ids := make([]uuid.UUID, len(out))
	for i, b := range out {
		ids[i] = b.ID
	}
	previews, err := exposurePreviews(ctx, s.DB, "story_beat_id", ids)
	for i := range out {
		out[i].SceneExposures = orEmpty(previews[out[i].ID])
	}
	s.answer(w, r, orEmpty(out), err)
}

func (s *Server) getStoryBeat(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "story_beat_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := s.storyBeat(r.Context(), s.DB, sc.ID, id)
	s.answer(w, r, b, err)
}

type storyBeatInput struct {
	b                             *Body
	name                          string
	order                         int
	textForMaster, textForPlayers *string
	imgURL                        *string
	parent                        *uuid.UUID
	locations, npcs               []uuid.UUID
	data                          map[string]any
	force                         bool
	exposures                     []exposureIn
	form                          cardForm
}

func readStoryBeatBody(b *Body) storyBeatInput {
	in := storyBeatInput{b: b}
	b.Required("name")
	if name := b.Str("name", false); name != nil {
		in.name = *name
	}
	b.Strs("tags")
	in.order = b.Int("order_num", 0)
	in.textForMaster = b.Str("text_for_master", true)
	in.textForPlayers = b.Str("text_for_players", true)
	in.imgURL = b.URL("img_url")
	in.parent = b.UUID("parent_story_beat_id")
	in.locations = b.UUIDs("location_ids")
	in.npcs = b.UUIDs("npc_ids")
	in.force = b.Bool("force", false)
	b.Str("card_version", true)
	in.data = b.Object("data")
	in.exposures = readExposures(b)
	return in
}

// storyBeatCheck — проверки у узла сюжета нет: Python отвечает эхом.
func storyBeatCheck(in storyBeatInput) upsertResult {
	return upsertResult{OK: true, Issues: []issue{}, Result: &EntityPayload{Data: in.data, Tags: []string{}}}
}

func (s *Server) validateStoryBeat(w http.ResponseWriter, r *http.Request) {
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
	in := readStoryBeatBody(b)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, storyBeatCheck(in), nil)
}

func readStoryBeat(r *http.Request) (storyBeatInput, error) {
	form, err := readCardForm(r, "img_file")
	if err != nil {
		return storyBeatInput{}, err
	}
	b, err := form.body()
	if err != nil {
		return storyBeatInput{}, err
	}
	in := readStoryBeatBody(b)
	in.form = form
	return in, b.Err()
}

// linkStoryBeat — связи узла с локациями и НПС сценария. Уже привязанное пропускается
// (у Python повтор падает с 500).
func linkStoryBeat(ctx context.Context, tx pgx.Tx, scenario, id uuid.UUID, in storyBeatInput) error {
	if ids := distinct(in.locations); len(ids) > 0 {
		if n, err := countInScenario(ctx, tx, "location", scenario, ids); err != nil {
			return err
		} else if n != len(ids) {
			return errBadRequest("Some locations not found in scenario")
		}
	}
	if ids := distinct(in.npcs); len(ids) > 0 {
		if n, err := countInScenario(ctx, tx, "npc", scenario, ids); err != nil {
			return err
		} else if n != len(ids) {
			return errBadRequest("Some NPC not found in scenario")
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO story_beat_location (story_beat_id, location_id)
		SELECT $1, unnest($2::uuid[]) ON CONFLICT DO NOTHING`, id, distinct(in.locations)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO story_beat_npc (story_beat_id, npc_id)
		SELECT $1, unnest($2::uuid[]) ON CONFLICT DO NOTHING`, id, distinct(in.npcs))
	return err
}

func (s *Server) createStoryBeat(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readStoryBeat(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc := e.Scenario.ID
	res := storyBeatCheck(in)
	out, err := inTx(ctx, s, func(tx pgx.Tx) (storyBeatOut, error) {
		id := uuid.New()
		tags, err := NewTags(ctx, tx, r, sc, nil)
		if err != nil {
			return storyBeatOut{}, err
		}
		img, err := s.image(in.form, "img_file", "story_beat/img", id, in.imgURL)
		if err != nil {
			return storyBeatOut{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO story_beat (id, scenario_id, name, order_num, text_for_master,
			text_for_players, img_url, parent_story_beat_id, tags) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			id, sc, in.name, in.order, in.textForMaster, in.textForPlayers, img, in.parent, jsonOrNull(tags)); err != nil {
			return storyBeatOut{}, err
		}
		if err := FrontTags(ctx, tx, sc, FrontStoryBeat, id, nil, tags); err != nil {
			return storyBeatOut{}, err
		}
		if err := linkStoryBeat(ctx, tx, sc, id, in); err != nil {
			return storyBeatOut{}, err
		}
		if err := syncExposures(ctx, tx, r, sc, "story_beat_id", id, in.exposures); err != nil {
			return storyBeatOut{}, err
		}
		if err := TouchEdited(ctx, tx, sc); err != nil {
			return storyBeatOut{}, err
		}
		return s.storyBeat(ctx, tx, sc, id)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"story_beats"}, nil)
	s.answer(w, r, withObject(res, "story_beat", out), nil)
}

func (s *Server) updateStoryBeat(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "story_beat_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc := e.Scenario.ID
	if _, err := s.storyBeat(ctx, s.DB, sc, id); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readStoryBeat(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	res := storyBeatCheck(in)
	out, err := inTx(ctx, s, func(tx pgx.Tx) (storyBeatOut, error) {
		// Меняется только присланное не пустым (exclude_none у Python); картинка без адреса остаётся.
		img, err := s.image(in.form, "img_file", "story_beat/img", id, in.imgURL)
		if err != nil {
			return storyBeatOut{}, err
		}
		var order *int
		if in.b.Has("order_num") {
			order = &in.order
		}
		if _, err := tx.Exec(ctx, `UPDATE story_beat SET name = $2, order_num = coalesce($3, order_num),
			text_for_master = coalesce($4, text_for_master), text_for_players = coalesce($5, text_for_players),
			img_url = coalesce($6, img_url), parent_story_beat_id = coalesce($7, parent_story_beat_id)
			WHERE id = $1`, id, in.name, order, in.textForMaster, in.textForPlayers, img, in.parent); err != nil {
			return storyBeatOut{}, err
		}
		if err := linkStoryBeat(ctx, tx, sc, id, in); err != nil {
			return storyBeatOut{}, err
		}
		if err := syncExposures(ctx, tx, r, sc, "story_beat_id", id, in.exposures); err != nil {
			return storyBeatOut{}, err
		}
		if err := TouchEdited(ctx, tx, sc); err != nil {
			return storyBeatOut{}, err
		}
		return s.storyBeat(ctx, tx, sc, id)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"story_beats"}, nil)
	s.answer(w, r, withObject(res, "story_beat", out), nil)
}

func (s *Server) deleteStoryBeat(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "story_beat_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		var source *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT source_entity_id FROM story_beat WHERE id = $1 AND scenario_id = $2`,
			id, e.Scenario.ID).Scan(&source)
		if errors.Is(err, pgx.ErrNoRows) {
			return struct{}{}, storyBeatNotFound
		}
		if err != nil {
			return struct{}{}, err
		}
		if err := launchedDeletable(e.Scenario, source); err != nil {
			return struct{}{}, err
		}
		obstacles, err := ownerObstacles(ctx, tx, "story_beat_id", id)
		if err != nil {
			return struct{}{}, err
		}
		// Как SQLAlchemy: вложенные узлы остаются без родителя.
		if _, err := tx.Exec(ctx, `UPDATE story_beat SET parent_story_beat_id = NULL WHERE parent_story_beat_id = $1`, id); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM story_beat WHERE id = $1`, id); err != nil {
			return struct{}{}, err
		}
		if err := dropLooseObstacles(ctx, tx, obstacles); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, TouchEdited(ctx, tx, e.Scenario.ID)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"story_beats"}, nil)
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

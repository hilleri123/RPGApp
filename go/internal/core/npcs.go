package core

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// НПС сценария — /scenarios/{id}/npcs (app/routes/npcs.py).

type npcOut struct {
	Name                  string         `json:"name"`
	Tags                  []string       `json:"tags"`
	DescriptionForMaster  *string        `json:"description_for_master"`
	DescriptionForPlayers *string        `json:"description_for_players"`
	IconURL               *string        `json:"icon_url"`
	ImgURL                *string        `json:"img_url"`
	CardVersion           *string        `json:"card_version"`
	ID                    uuid.UUID      `json:"id"`
	SourceEntityID        *uuid.UUID     `json:"source_entity_id"`
	CopiedFrom            *uuid.UUID     `json:"copied_from"`
	Data                  map[string]any `json:"data"`
	OwnedItems            []itemOut      `json:"owned_items"`
	Containers            []containerOut `json:"containers"`
}

type npcListItem struct {
	Name                  string     `json:"name"`
	Tags                  []string   `json:"tags"`
	DescriptionForMaster  *string    `json:"description_for_master"`
	DescriptionForPlayers *string    `json:"description_for_players"`
	IconURL               *string    `json:"icon_url"`
	ImgURL                *string    `json:"img_url"`
	ID                    uuid.UUID  `json:"id"`
	ExposureNames         []string   `json:"exposure_names"`
	source                *uuid.UUID // для удаления
}

var npcNotFound = failure{status: http.StatusNotFound, detail: "NPC не найден"}

func (s *Server) npc(ctx context.Context, q querier, scenario, id uuid.UUID) (npcOut, error) {
	return s.npcIn(ctx, q, "scenario_id = $2", scenario, id, npcNotFound)
}

// npcIn — НПС в границах scope (условие на $2 = scope); у шаблонов это состав набора.
func (s *Server) npcIn(ctx context.Context, q querier, where string, scope, id uuid.UUID, notFound error) (npcOut, error) {
	var n npcOut
	var data *string
	err := q.QueryRow(ctx, `SELECT id, name, tags, description_for_master, description_for_players, icon_url, img_url,
		source_entity_id, copied_from, data::text FROM npc WHERE id = $1 AND `+where, id, scope).
		Scan(&n.ID, &n.Name, &n.Tags, &n.DescriptionForMaster, &n.DescriptionForPlayers, &n.IconURL, &n.ImgURL,
			&n.SourceEntityID, &n.CopiedFrom, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return n, notFound
	}
	if err != nil {
		return n, err
	}
	n.IconURL, n.ImgURL = httpURL(n.IconURL), httpURL(n.ImgURL)
	n.Data = jsonObject(data)
	if n.Containers, err = ownerContainers(ctx, q, "npc_id", id); err != nil {
		return n, err
	}
	if n.Containers == nil {
		n.Containers = []containerOut{}
	}
	n.OwnedItems, err = ownedItems(ctx, q, "npc_id", id, n.Containers)
	return n, err
}

func (n npcOut) stamp() (npcOut, error) {
	n.CardVersion = nil
	v, err := fingerprint(n)
	n.CardVersion = &v
	return n, err
}

func (s *Server) npcRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /scenarios/{scenario_id}/npcs/validate", s.validateRoute("npc"))
	mux.HandleFunc("GET /scenarios/{scenario_id}/npcs", s.listNPCs)
	mux.HandleFunc("GET /scenarios/{scenario_id}/npcs/{npc_id}", s.getNPC)
	mux.HandleFunc("POST /scenarios/{scenario_id}/npcs", s.createNPC)
	mux.HandleFunc("PUT /scenarios/{scenario_id}/npcs/{npc_id}", s.updateNPC)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/npcs/{npc_id}", s.deleteNPC)
}

func (s *Server) listNPCs(w http.ResponseWriter, r *http.Request) {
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
	rows, err := s.DB.Query(ctx, `SELECT id, name, tags, description_for_master, description_for_players, icon_url, img_url
		FROM npc WHERE scenario_id = $1 ORDER BY name OFFSET $2 LIMIT $3`, sc.ID, skip, limit)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (npcListItem, error) {
		var n npcListItem
		err := r.Scan(&n.ID, &n.Name, &n.Tags, &n.DescriptionForMaster, &n.DescriptionForPlayers, &n.IconURL, &n.ImgURL)
		n.IconURL, n.ImgURL = httpURL(n.IconURL), httpURL(n.ImgURL)
		return n, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ids := make([]uuid.UUID, len(out))
	for i, n := range out {
		ids[i] = n.ID
	}
	names, err := exposureNames(ctx, s.DB, "scene_exposure_npc", "npc_id", ids)
	for i := range out {
		out[i].ExposureNames = names[out[i].ID]
		if out[i].ExposureNames == nil {
			out[i].ExposureNames = []string{}
		}
	}
	if out == nil {
		out = []npcListItem{}
	}
	s.answer(w, r, out, err)
}

func (s *Server) getNPC(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "npc_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	n, err := s.npc(r.Context(), s.DB, sc.ID, id)
	if err == nil {
		n, err = n.stamp()
	}
	s.answer(w, r, n, err)
}

// npcInput — карточка НПС из формы.
type npcInput struct {
	cardFields
	owned []ownedLink
	form  cardForm
}

func readNPC(r *http.Request) (npcInput, error) {
	form, err := readCardForm(r, "icon_file", "img_file")
	if err != nil {
		return npcInput{}, err
	}
	b, err := form.body()
	if err != nil {
		return npcInput{}, err
	}
	in := npcInput{cardFields: readCardFields(b), form: form}
	in.owned = readOwnedLinks(b, "owned_items")
	return in, b.Err()
}

func (s *Server) createNPC(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readNPC(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	res, err := s.check(ctx, e.Scenario, "npc", in.cardFields)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !res.OK && !in.Force {
		s.answer(w, r, withObject(res, "npc", nil), nil)
		return
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (npcOut, error) {
		id := uuid.New()
		tags, err := NewTags(ctx, tx, r, e.Scenario.ID, res.Result.Tags)
		if err != nil {
			return npcOut{}, err
		}
		icon, err := s.image(in.form, "icon_file", "npc/icon", id, in.IconURL)
		if err != nil {
			return npcOut{}, err
		}
		img, err := s.image(in.form, "img_file", "npc/img", id, in.ImgURL)
		if err != nil {
			return npcOut{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO npc (id, scenario_id, name, description_for_master, description_for_players,
			icon_url, img_url, data, tags) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			id, e.Scenario.ID, in.Name, in.DescriptionForMaster, in.DescriptionForPlayers, icon, img,
			jsonText(res.Result.Data), jsonOrNull(tags)); err != nil {
			return npcOut{}, err
		}
		if err := FrontTags(ctx, tx, e.Scenario.ID, FrontNPC, id, nil, tags); err != nil {
			return npcOut{}, err
		}
		if err := applyOwnership(ctx, tx, e.Scenario.ID, "npc_id", id, in.owned); err != nil {
			return npcOut{}, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return npcOut{}, err
		}
		return s.npc(ctx, tx, e.Scenario.ID, id)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"npcs"}, nil)
	s.answer(w, r, withObject(res, "npc", out), nil)
}

func (s *Server) updateNPC(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "npc_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.npc(ctx, s.DB, e.Scenario.ID, id); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readNPC(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var res upsertResult
	out, err := inTx(ctx, s, func(tx pgx.Tx) (*npcOut, error) {
		cur, err := s.npc(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return nil, err
		}
		if err := checkCard(cur, in.CardVersion); err != nil {
			return nil, err
		}
		if res, err = s.check(ctx, e.Scenario, "npc", in.cardFields); err != nil {
			return nil, err
		}
		if !res.OK && !in.Force {
			return nil, nil
		}
		b := in.b
		master, players := cur.DescriptionForMaster, cur.DescriptionForPlayers
		if b.Has("description_for_master") && in.DescriptionForMaster != nil {
			master = in.DescriptionForMaster
		}
		if b.Has("description_for_players") && in.DescriptionForPlayers != nil {
			players = in.DescriptionForPlayers
		}
		// Картинки берутся из карточки как есть: не прислали — картинки нет.
		icon, err := s.image(in.form, "icon_file", "npc/icon", id, in.IconURL)
		if err != nil {
			return nil, err
		}
		img, err := s.image(in.form, "img_file", "npc/img", id, in.ImgURL)
		if err != nil {
			return nil, err
		}
		tags := res.Result.Tags
		if _, err := tx.Exec(ctx, `UPDATE npc SET name = $2, description_for_master = $3, description_for_players = $4,
			icon_url = $5, img_url = $6, data = $7, tags = $8 WHERE id = $1`,
			id, in.Name, master, players, icon, img, jsonText(res.Result.Data), jsonText(tags)); err != nil {
			return nil, err
		}
		if err := FrontTags(ctx, tx, e.Scenario.ID, FrontNPC, id, cur.Tags, tags); err != nil {
			return nil, err
		}
		if err := applyOwnership(ctx, tx, e.Scenario.ID, "npc_id", id, in.owned); err != nil {
			return nil, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return nil, err
		}
		fresh, err := s.npc(ctx, tx, e.Scenario.ID, id)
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
		s.answer(w, r, withObject(res, "npc", nil), nil)
		return
	}
	s.notify(ctx, e.Scenario, []string{"npcs"}, nil)
	s.answer(w, r, withObject(res, "npc", out), nil)
}

func (s *Server) deleteNPC(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "npc_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		var source *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT source_entity_id FROM npc WHERE id = $1 AND scenario_id = $2`, id, e.Scenario.ID).Scan(&source)
		if errors.Is(err, pgx.ErrNoRows) {
			return struct{}{}, npcNotFound
		}
		if err != nil {
			return struct{}{}, err
		}
		if err := launchedDeletable(e.Scenario, source); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM npc WHERE id = $1`, id); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, TouchEdited(ctx, tx, e.Scenario.ID)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"npcs"}, &id)
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

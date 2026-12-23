package core

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Удаления, которые на Python держатся на каскадах SQLAlchemy. Go повторяет итог: что ORM
// удаляет сам, Go удаляет явно, где ORM обнуляет ссылку — обнуляет, остальное делает база.

func (s *Server) deleteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("DELETE /scenarios/{scenario_id}", s.deleteScenario)
	mux.HandleFunc("DELETE /access_groups/{group_id}", s.deleteGroup)
	mux.HandleFunc("POST /scenarios/{scenario_id}/icon", s.addScenarioIcon)
}

func (s *Server) deleteScenario(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.scenarioFromPath(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	perm, err := s.permission(ctx, s.DB, u, sc)
	if err == nil && !atLeast(perm, PermAll) {
		err = failure{status: http.StatusForbidden, detail: "Недостаточно прав для удаления"}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var linked bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM game_session WHERE scenario_id = $1)`, sc.ID).Scan(&linked); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if linked {
		s.answer(w, r, nil, failure{status: http.StatusConflict, detail: "Нельзя удалить сценарий: есть связанные игровые сессии"})
		return
	}
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error { return dropScenario(ctx, tx, sc.ID) }); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// dropScenario — db.delete(scenario) со всеми каскадами модели Scenario.
func dropScenario(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	for _, q := range []string{
		// Ссылки, которые ORM обнуляет у тех, кто остаётся.
		`UPDATE player_character SET location_id = NULL WHERE location_id IN (SELECT id FROM location WHERE scenario_id = $1)`,
		`UPDATE map_object_polygon SET source_location_id = NULL WHERE source_location_id IN (SELECT id FROM location WHERE scenario_id = $1)`,
		`UPDATE map_object_polygon SET target_location_id = NULL WHERE target_location_id IN (SELECT id FROM location WHERE scenario_id = $1)`,
		`UPDATE location SET parent_location_id = NULL WHERE parent_location_id IN (SELECT id FROM location WHERE scenario_id = $1)`,
		`UPDATE game_time_event SET note_id = NULL WHERE note_id IN (SELECT id FROM note WHERE scenario_id = $1)`,
		`UPDATE note SET parent_note_id = NULL WHERE parent_note_id IN (SELECT id FROM note WHERE scenario_id = $1)`,
		`UPDATE story_beat SET parent_story_beat_id = NULL
			WHERE parent_story_beat_id IN (SELECT id FROM story_beat WHERE scenario_id = $1)`,
		`UPDATE scenario_tag SET front_id = NULL WHERE front_id IN (SELECT id FROM front WHERE scenario_id = $1)`,
		// Этого база сама не удаляет.
		`DELETE FROM master_group_scenario_access WHERE scenario_id = $1`,
		`DELETE FROM npc WHERE scenario_id = $1`,
		`DELETE FROM scenario WHERE id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) deleteGroup(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "group_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var found uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM master_group WHERE id = $1`, id).Scan(&found); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM user_master_group WHERE master_group_id = $1`,
			`DELETE FROM master_group_scenario_access WHERE master_group_id = $1`,
			`DELETE FROM master_group WHERE id = $1`,
		} {
			if _, err := tx.Exec(ctx, q, id); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = failure{status: http.StatusNotFound, detail: "Группа не найдена"}
	}
	s.answer(w, r, map[string]string{"message": "Группа успешно удалена"}, err)
}

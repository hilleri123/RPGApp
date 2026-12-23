package core

import (
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// addScenarioIcon — POST /scenarios/{id}/icon, файл в поле icon. Python писал адрес в несуществующее
// поле модели и иконку терял; Go кладёт её в icon_url, как правка сценария.
func (s *Server) addScenarioIcon(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, idErr := PathID(r, "scenario_id")
	var hasIcon bool
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") && r.ParseMultipartForm(maxUpload) == nil {
		hasIcon = len(r.MultipartForm.File["icon"]) > 0
	}
	var missing error
	if !hasIcon {
		missing = failure{status: http.StatusUnprocessableEntity, problems: []problem{
			{Type: "missing", Loc: []any{"body", "icon"}, Msg: "Field required"}}}
	}
	if err := mergeProblems(idErr, missing); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	perm, err := s.permission(ctx, s.DB, u, sc)
	if err == nil && !atLeast(perm, PermEditFull) {
		err = noAccess
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	url, err := s.Media.Save("icons", uuid.NewString(), r.MultipartForm.File["icon"][0])
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (scenarioOut, error) {
		if _, err := tx.Exec(ctx, `UPDATE scenario SET icon_url = $2 WHERE id = $1`, id, url); err != nil {
			return scenarioOut{}, err
		}
		if err := TouchEdited(ctx, tx, id); err != nil {
			return scenarioOut{}, err
		}
		return s.scenarioByID(ctx, tx, id)
	})
	s.answer(w, r, out, err)
}

package core

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Запас жестов игрока этой игры (routes/prepared_seeds.py): нарисованные заранее картинки для бросков.

const (
	seedStock    = 40
	seedMaxChars = 500_000
	seedPrefix   = "data:image/png;base64,"
)

type seedOut struct {
	ID        uuid.UUID `json:"id"`
	Position  int       `json:"position"`
	Image     string    `json:"image"`
	CreatedAt *pyTime   `json:"created_at"`
}

func (s *Server) seedRoutes(mux *http.ServeMux) {
	for _, tail := range []string{"", "/{$}"} {
		mux.HandleFunc("GET /sessions/{session_id}/prepared-seeds"+tail, s.listSeeds)
		mux.HandleFunc("POST /sessions/{session_id}/prepared-seeds"+tail, s.addSeed)
	}
	mux.HandleFunc("DELETE /sessions/{session_id}/prepared-seeds/{seed_id}", s.deleteSeed)
	mux.HandleFunc("PUT /sessions/{session_id}/prepared-seeds/reorder", s.reorderSeeds)
}

// seedPlayer — игрок этой игры; кто не игрок, тому 404.
func (s *Server) seedPlayer(ctx context.Context, session uuid.UUID, user uuid.UUID) (uuid.UUID, error) {
	var player uuid.UUID
	err := s.DB.QueryRow(ctx, `SELECT id FROM player WHERE game_session_id = $1 AND user_id = $2 LIMIT 1`,
		session, user).Scan(&player)
	if errors.Is(err, pgx.ErrNoRows) {
		return player, failure{status: http.StatusNotFound, detail: "Вы не игрок этой сессии"}
	}
	return player, err
}

func seedList(ctx context.Context, q querier, player uuid.UUID) ([]seedOut, error) {
	rows, err := q.Query(ctx, `SELECT id, position, image, created_at FROM prepared_roll_seed WHERE player_id = $1
		ORDER BY position, created_at, id`, player)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (seedOut, error) {
		var o seedOut
		var created *time.Time
		err := r.Scan(&o.ID, &o.Position, &o.Image, &created)
		o.CreatedAt = pyTimeOrNil(created)
		return o, err
	})
	return orEmpty(out), err
}

// seedRequest — кто спрашивает и про какую игру; ошибки пути и тела — одним 422.
func (s *Server) seedRequest(w http.ResponseWriter, r *http.Request, parse func(*Body)) (uuid.UUID, error) {
	u, err := s.Who(w, r)
	if err != nil {
		return uuid.Nil, err
	}
	session, pathErr := PathID(r, "session_id")
	var bodyErr error
	if parse != nil {
		raw, err := readRaw(r)
		if err != nil {
			return uuid.Nil, err
		}
		b, err := modelBody(raw)
		if err == nil {
			parse(b)
			err = b.Err()
		}
		bodyErr = err
	}
	extra := []error{pathErr}
	if r.PathValue("seed_id") != "" {
		_, seedErr := PathID(r, "seed_id")
		extra = append(extra, seedErr)
	}
	if err := mergeProblems(append(extra, bodyErr)...); err != nil {
		return uuid.Nil, err
	}
	return s.seedPlayer(r.Context(), session, u.ID)
}

func (s *Server) listSeeds(w http.ResponseWriter, r *http.Request) {
	player, err := s.seedRequest(w, r, nil)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := seedList(r.Context(), s.DB, player)
	s.answer(w, r, out, err)
}

func (s *Server) addSeed(w http.ResponseWriter, r *http.Request) {
	var image *string
	player, err := s.seedRequest(w, r, func(b *Body) {
		b.Required("image")
		image = b.Str("image", false)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	switch {
	case !strings.HasPrefix(*image, seedPrefix):
		err = failure{status: http.StatusBadRequest, detail: "Жест должен быть PNG data-URL"}
	case utf8.RuneCountInString(*image) > seedMaxChars:
		err = failure{status: http.StatusBadRequest, detail: "Картинка жеста слишком большая"}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (seedOut, error) {
		have, err := seedList(ctx, tx, player)
		if err != nil {
			return seedOut{}, err
		}
		if len(have) >= seedStock {
			return seedOut{}, failure{status: http.StatusBadRequest, detail: "В запасе уже максимум жестов"}
		}
		position := 0
		if len(have) > 0 {
			position = have[len(have)-1].Position + 1
		}
		var o seedOut
		var created time.Time
		err = tx.QueryRow(ctx, `INSERT INTO prepared_roll_seed (id, player_id, position, image) VALUES ($1, $2, $3, $4)
			RETURNING id, position, image, created_at`, uuid.New(), player, position, *image).
			Scan(&o.ID, &o.Position, &o.Image, &created)
		o.CreatedAt = pyTimeOrNil(&created)
		return o, err
	})
	s.answer(w, r, out, err)
}

func (s *Server) deleteSeed(w http.ResponseWriter, r *http.Request) {
	player, err := s.seedRequest(w, r, nil)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	seed, _ := PathID(r, "seed_id")
	tag, err := s.DB.Exec(r.Context(), `DELETE FROM prepared_roll_seed WHERE id = $1 AND player_id = $2`, seed, player)
	if err == nil && tag.RowsAffected() == 0 {
		err = failure{status: http.StatusNotFound, detail: "Жест не найден"}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

func (s *Server) reorderSeeds(w http.ResponseWriter, r *http.Request) {
	var ids []uuid.UUID
	player, err := s.seedRequest(w, r, func(b *Body) {
		if b.Has("ids") && b.Raw("ids") == nil {
			b.bad("ids", "list_type", "Input should be a valid list")
			return
		}
		ids = b.UUIDs("ids")
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) ([]seedOut, error) {
		have, err := seedList(ctx, tx, player)
		if err != nil {
			return nil, err
		}
		known := map[uuid.UUID]bool{}
		for _, seed := range have {
			known[seed.ID] = true
		}
		asked := map[uuid.UUID]bool{}
		for _, id := range ids {
			asked[id] = true
		}
		same := len(asked) == len(known) && len(ids) == len(have)
		for id := range asked {
			same = same && known[id]
		}
		if !same {
			return nil, failure{status: http.StatusBadRequest, detail: "Список порядка должен содержать все жесты запаса"}
		}
		for i, id := range ids {
			if _, err := tx.Exec(ctx, `UPDATE prepared_roll_seed SET position = $2 WHERE id = $1`, id, i); err != nil {
				return nil, err
			}
		}
		return seedList(ctx, tx, player)
	})
	s.answer(w, r, out, err)
}

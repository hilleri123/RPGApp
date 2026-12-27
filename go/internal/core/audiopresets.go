package core

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Заготовка трека: кусок файла от start_sec до end_sec, по кругу или один раз, своя громкость.
// Экспозиция ссылается на заготовку (scene_exposure_audio.preset_id); без заготовки трек
// играет целиком с настройками самой связи. Заготовки общие, как и треки.

var presetNotFound = failure{status: http.StatusNotFound, detail: "Preset not found"}

type audioPresetOut struct {
	ID           uuid.UUID `json:"id"`
	AudioTrackID uuid.UUID `json:"audio_track_id"`
	Name         string    `json:"name"`
	StartSec     pyFloat   `json:"start_sec"`
	EndSec       *pyFloat  `json:"end_sec"`
	Loop         bool      `json:"loop"`
	Volume       pyFloat   `json:"volume"`
	FadeIn       pyFloat   `json:"fade_in"`
	FadeOut      pyFloat   `json:"fade_out"`
	OrderNum     int       `json:"order_num"`
}

const presetCols = `p.id, p.audio_track_id, p.name, p.start_sec, p.end_sec, p.loop, p.volume, p.fade_in, p.fade_out, p.order_num`

func scanPreset(row pgx.Row) (audioPresetOut, error) {
	var p audioPresetOut
	var start, volume, fadeIn, fadeOut float64
	var end *float64
	err := row.Scan(&p.ID, &p.AudioTrackID, &p.Name, &start, &end, &p.Loop, &volume, &fadeIn, &fadeOut, &p.OrderNum)
	p.StartSec, p.Volume, p.FadeIn, p.FadeOut = pyFloat(start), pyFloat(volume), pyFloat(fadeIn), pyFloat(fadeOut)
	if end != nil {
		e := pyFloat(*end)
		p.EndSec = &e
	}
	return p, err
}

func (s *Server) preset(ctx context.Context, q querier, id uuid.UUID) (audioPresetOut, error) {
	p, err := scanPreset(q.QueryRow(ctx, `SELECT `+presetCols+` FROM audio_preset p WHERE p.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, presetNotFound
	}
	return p, err
}

// trackPresets — заготовки треков, по порядку.
func trackPresets(ctx context.Context, q querier, tracks []uuid.UUID) (map[uuid.UUID][]audioPresetOut, error) {
	rows, err := q.Query(ctx, `SELECT `+presetCols+` FROM audio_preset p WHERE p.audio_track_id = ANY($1)
		ORDER BY p.order_num, p.created_at, p.id`, tracks)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID][]audioPresetOut{}
	for rows.Next() {
		p, err := scanPreset(rows)
		if err != nil {
			return nil, err
		}
		out[p.AudioTrackID] = append(out[p.AudioTrackID], p)
	}
	return out, rows.Err()
}

// withPresets дописывает трекам их заготовки.
func withPresets(ctx context.Context, q querier, list []audioTrackOut) error {
	ids := make([]uuid.UUID, 0, len(list))
	for _, t := range list {
		ids = append(ids, t.ID)
	}
	by, err := trackPresets(ctx, q, ids)
	if err != nil {
		return err
	}
	for i := range list {
		presets := orEmpty(by[list[i].ID])
		list[i].Presets = &presets
	}
	return nil
}

// presetOfTrack проверяет, что заготовка есть и принадлежит треку.
func presetOfTrack(ctx context.Context, q querier, preset *uuid.UUID, track uuid.UUID) error {
	if preset == nil {
		return nil
	}
	var owner uuid.UUID
	err := q.QueryRow(ctx, `SELECT audio_track_id FROM audio_preset WHERE id = $1`, *preset).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return presetNotFound
	}
	if err != nil {
		return err
	}
	if owner != track {
		return errBadRequest("Preset belongs to another track")
	}
	return nil
}

type presetIn struct {
	name                           *string
	start, volume, fadeIn, fadeOut *float64
	end                            *float64
	endSent                        bool
	loop                           *bool
	order                          *int
}

func readPreset(b *Body) presetIn {
	in := presetIn{name: b.Str("name", false), start: b.FloatOrNil("start_sec"), end: b.FloatOrNil("end_sec"),
		endSent: b.Has("end_sec"), volume: b.FloatOrNil("volume"), fadeIn: b.FloatOrNil("fade_in"),
		fadeOut: b.FloatOrNil("fade_out")}
	if b.Has("loop") {
		v := b.Bool("loop", true)
		in.loop = &v
	}
	if b.Has("order_num") {
		v := b.Int("order_num", 0)
		in.order = &v
	}
	return in
}

// apply накладывает правку на заготовку и проверяет, что кусок осмыслен.
func (in presetIn) apply(p *audioPresetOut) error {
	if in.name != nil {
		p.Name = strings.TrimSpace(*in.name)
	}
	set := func(dst *pyFloat, v *float64) {
		if v != nil {
			*dst = pyFloat(*v)
		}
	}
	set(&p.StartSec, in.start)
	set(&p.Volume, in.volume)
	set(&p.FadeIn, in.fadeIn)
	set(&p.FadeOut, in.fadeOut)
	if in.endSent {
		p.EndSec = nil
		if in.end != nil {
			e := pyFloat(*in.end)
			p.EndSec = &e
		}
	}
	if in.loop != nil {
		p.Loop = *in.loop
	}
	if in.order != nil {
		p.OrderNum = *in.order
	}
	finite := func(v pyFloat) bool { return !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0) }
	switch {
	case p.Name == "":
		return errBadRequest("Preset name is required")
	case !finite(p.StartSec) || p.StartSec < 0:
		return errBadRequest("start_sec must be zero or more")
	case p.EndSec != nil && (!finite(*p.EndSec) || *p.EndSec <= p.StartSec):
		return errBadRequest("end_sec must be after start_sec")
	case !finite(p.Volume) || p.Volume < 0 || p.Volume > 1:
		return errBadRequest("volume must be from 0 to 1")
	case !finite(p.FadeIn) || p.FadeIn < 0 || !finite(p.FadeOut) || p.FadeOut < 0:
		return errBadRequest("fades must be zero or more")
	}
	return nil
}

func (s *Server) presetRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /audio/presets", s.createPreset)
	mux.HandleFunc("PATCH /audio/presets/{preset_id}", s.updatePreset)
	mux.HandleFunc("DELETE /audio/presets/{preset_id}", s.deletePreset)
}

func (s *Server) createPreset(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("audio_track_id")
	b.Required("name")
	track := b.UUID("audio_track_id")
	in := readPreset(b)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.track(ctx, *track); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	p := audioPresetOut{ID: uuid.New(), AudioTrackID: *track, Loop: true, Volume: 1}
	if err := in.apply(&p); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if in.order == nil {
		if err := s.DB.QueryRow(ctx, `SELECT coalesce(max(order_num) + 1, 0) FROM audio_preset WHERE audio_track_id = $1`,
			*track).Scan(&p.OrderNum); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO audio_preset (id, audio_track_id, name, start_sec, end_sec, loop, volume,
		fade_in, fade_out, order_num) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, presetArgs(p)...); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusCreated, p)
}

func presetArgs(p audioPresetOut) []any {
	var end *float64
	if p.EndSec != nil {
		e := float64(*p.EndSec)
		end = &e
	}
	return []any{p.ID, p.AudioTrackID, p.Name, float64(p.StartSec), end, p.Loop, float64(p.Volume),
		float64(p.FadeIn), float64(p.FadeOut), p.OrderNum}
}

func (s *Server) updatePreset(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "preset_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := readPreset(b)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (audioPresetOut, error) {
		p, err := scanPreset(tx.QueryRow(ctx, `SELECT `+presetCols+` FROM audio_preset p WHERE p.id = $1 FOR UPDATE`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return p, presetNotFound
		}
		if err != nil {
			return p, err
		}
		if err := in.apply(&p); err != nil {
			return p, err
		}
		_, err = tx.Exec(ctx, `UPDATE audio_preset SET audio_track_id = $2, name = $3, start_sec = $4, end_sec = $5,
			loop = $6, volume = $7, fade_in = $8, fade_out = $9, order_num = $10 WHERE id = $1`, presetArgs(p)...)
		return p, err
	})
	s.answer(w, r, out, err)
}

func (s *Server) deletePreset(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "preset_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	// Связи экспозиций с ней остаются и играют трек целиком (ON DELETE SET NULL).
	tag, err := s.DB.Exec(r.Context(), `DELETE FROM audio_preset WHERE id = $1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		err = presetNotFound
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func presetsByID(ctx context.Context, q querier, ids []uuid.UUID) (map[uuid.UUID]audioPresetOut, error) {
	rows, err := q.Query(ctx, `SELECT `+presetCols+` FROM audio_preset p WHERE p.id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]audioPresetOut{}
	for rows.Next() {
		p, err := scanPreset(rows)
		if err != nil {
			return nil, err
		}
		out[p.ID] = p
	}
	return out, rows.Err()
}

// importPreset находит заготовку из архива у трека: та же по id, иначе по имени, иначе новая.
// Кривую заготовку пропускает: связь тогда играет трек целиком.
func (im *importer) importPreset(track uuid.UUID, raw any) (*uuid.UUID, error) {
	entry, ok := raw.(map[string]any)
	if !ok {
		return nil, nil
	}
	name, _ := entry["name"].(string)
	p := audioPresetOut{ID: uuid.New(), AudioTrackID: track, Name: strings.TrimSpace(name),
		StartSec: pyFloat(numberOr(entry["start_sec"], 0)), Loop: true, Volume: pyFloat(numberOr(entry["volume"], 1)),
		FadeIn: pyFloat(numberOr(entry["fade_in"], 0)), FadeOut: pyFloat(numberOr(entry["fade_out"], 0)),
		OrderNum: int(numberOr(entry["order_num"], 0))}
	if v, has := entry["loop"]; has {
		p.Loop = truthy(v)
	}
	if v, has := entry["end_sec"]; has && v != nil {
		e := pyFloat(numberOr(v, 0))
		p.EndSec = &e
	}
	if (presetIn{}).apply(&p) != nil {
		im.skipped("audio_preset")
		return nil, nil
	}
	if raw, err := parseID(entry["id"]); err == nil && raw != nil {
		id := raw.(uuid.UUID)
		var owner uuid.UUID
		err := im.tx.QueryRow(im.ctx, `SELECT audio_track_id FROM audio_preset WHERE id = $1`, id).Scan(&owner)
		if err == nil && owner == track {
			return &id, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	var found uuid.UUID
	err := im.tx.QueryRow(im.ctx, `SELECT id FROM audio_preset WHERE audio_track_id = $1 AND name = $2
		ORDER BY order_num, created_at, id LIMIT 1`, track, p.Name).Scan(&found)
	if err == nil {
		return &found, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if _, err := im.tx.Exec(im.ctx, `INSERT INTO audio_preset (id, audio_track_id, name, start_sec, end_sec, loop, volume,
		fade_in, fade_out, order_num) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, presetArgs(p)...); err != nil {
		return nil, err
	}
	im.created("audio_preset")
	return &p.ID, nil
}

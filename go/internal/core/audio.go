package core

import (
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Музыка — app/routes/audio.py: треки в /media/audio и их привязка к заготовкам сцен.
// Библиотека общая для мастеров: слушают и берут в сценарий все, а переименовать или стереть
// трек может тот, кто его загрузил, или админ. Музыку экспозиции правит тот, кто правит сценарий.

var (
	trackNotFound    = failure{status: http.StatusNotFound, detail: "Track not found"}
	linkNotFound     = failure{status: http.StatusNotFound, detail: "Link not found"}
	notYourTrack     = failure{status: http.StatusForbidden, detail: "Трек загрузил другой мастер: менять его может только он"}
	exposureNotFound = failure{status: http.StatusNotFound, detail: "Exposure not found"}
	audioSuffixes    = []string{".mp3", ".ogg", ".wav", ".flac", ".aac", ".m4a", ".opus"}
)

const audioCols = `t.id, t.name, t.description, t.url, t.duration, t.file_size, t.mime_type, t.tags::text, t.created_by`

func scanTrack(dest []any, t *audioTrackOut, tags **string) []any {
	return append(dest, &t.ID, &t.Name, &t.Description, &t.URL, &t.Duration, &t.FileSize, &t.MimeType, tags, &t.CreatedBy)
}

func finishTrack(t *audioTrackOut, tags *string) {
	if tags != nil && *tags != "null" {
		t.Tags = orEmpty(tagList(*tags))
	}
}

func (s *Server) track(ctx context.Context, id uuid.UUID) (audioTrackOut, error) {
	var t audioTrackOut
	var tags *string
	err := s.DB.QueryRow(ctx, `SELECT `+audioCols+` FROM audio_track t WHERE t.id = $1`, id).Scan(scanTrack(nil, &t, &tags)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, trackNotFound
	}
	finishTrack(&t, tags)
	return t, err
}

// ownTrack — трек, который этому человеку можно менять. Трек без хозяина правит любой мастер.
func (s *Server) ownTrack(ctx context.Context, u User, id uuid.UUID) (audioTrackOut, error) {
	t, err := s.track(ctx, id)
	if err == nil && t.CreatedBy != nil && *t.CreatedBy != u.ID && !u.IsAdmin {
		err = notYourTrack
	}
	return t, err
}

// exposureAccess — право на сценарий, которому принадлежит экспозиция.
func (s *Server) exposureAccess(ctx context.Context, u User, exposure uuid.UUID, need string) error {
	var id uuid.UUID
	err := s.DB.QueryRow(ctx, `SELECT scenario_id FROM scene_exposure WHERE id = $1`, exposure).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return exposureNotFound
	}
	if err != nil {
		return err
	}
	sc, err := s.scenario(ctx, s.DB, id)
	if err == nil {
		_, err = s.RequireScenario(ctx, u, sc, need, false)
	}
	return err
}

func (s *Server) audioRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /audio", s.listTracks)
	mux.HandleFunc("POST /audio", s.uploadTrack)
	mux.HandleFunc("GET /audio/{track_id}", s.getTrack)
	mux.HandleFunc("PATCH /audio/{track_id}", s.updateTrack)
	mux.HandleFunc("DELETE /audio/{track_id}", s.deleteTrack)
	mux.HandleFunc("GET /audio/exposure/{exposure_id}", s.exposureAudio)
	mux.HandleFunc("POST /audio/exposure/{exposure_id}", s.addExposureAudio)
	mux.HandleFunc("PATCH /audio/exposure/{exposure_id}/{track_id}", s.updateExposureAudio)
	mux.HandleFunc("DELETE /audio/exposure/{exposure_id}/{track_id}", s.removeExposureAudio)
	s.presetRoutes(mux)
}

// atLeastZero — Query(ge=0) у FastAPI.
func (q *query) atLeastZero(name string, v int) {
	if v < 0 {
		q.problems = append(q.problems, problem{Type: "greater_than_equal", Loc: []any{"query", name},
			Msg: "Input should be greater than or equal to 0"})
	}
}

func (s *Server) listTracks(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	limit, offset := q.Int("limit", 50), q.Int("offset", 0)
	q.atLeastZero("limit", limit)
	q.atLeastZero("offset", offset)
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	params := r.URL.Query()
	where, args := []string{"true"}, []any{limit, offset}
	if search := params.Get("search"); search != "" {
		args = append(args, "%"+search+"%")
		where = append(where, `(t.name ILIKE $3 OR t.description ILIKE $3 OR t.tags::text ILIKE $3)`)
	}
	if tag := params.Get("tag"); tag != "" {
		raw, _ := json.Marshal([]string{tag})
		args = append(args, string(raw))
		where = append(where, `t.tags::jsonb @> $`+strconv.Itoa(len(args))+`::jsonb`)
	}
	rows, err := s.DB.Query(r.Context(), `SELECT `+audioCols+` FROM audio_track t WHERE `+strings.Join(where, " AND ")+
		` ORDER BY t.created_at DESC LIMIT $1 OFFSET $2`, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (audioTrackOut, error) {
		var t audioTrackOut
		var tags *string
		err := r.Scan(scanTrack(nil, &t, &tags)...)
		finishTrack(&t, tags)
		return t, err
	})
	out = orEmpty(out)
	if err == nil {
		err = withPresets(r.Context(), s.DB, out)
	}
	s.answer(w, r, out, err)
}

func (s *Server) getTrack(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "track_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	t, err := s.track(r.Context(), id)
	if err == nil {
		list := []audioTrackOut{t}
		err = withPresets(r.Context(), s.DB, list)
		t = list[0]
	}
	s.answer(w, r, t, err)
}

func isAudio(contentType, filename string) bool {
	if strings.HasPrefix(contentType, "audio/") {
		return true
	}
	return filename != "" && slices.Contains(audioSuffixes, strings.ToLower(suffix(filename)))
}

func (s *Server) uploadTrack(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := r.ParseMultipartForm(maxUpload); err != nil || r.MultipartForm == nil {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "There was an error parsing the body"})
			return
		}
	}
	var file *multipart.FileHeader
	if r.MultipartForm != nil {
		if list := r.MultipartForm.File["file"]; len(list) > 0 {
			file = list[0]
		}
	}
	if file == nil {
		s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{{
			Type: "missing", Loc: []any{"body", "file"}, Msg: "Field required"}}})
		return
	}
	contentType := file.Header.Get("Content-Type")
	if !isAudio(contentType, file.Filename) {
		s.answer(w, r, nil, errBadRequest("File must be an audio file"))
		return
	}
	id := uuid.New()
	url, err := s.Media.Save("audio", id.String(), file)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	params := r.URL.Query()
	name := params.Get("name")
	if name == "" {
		if name = file.Filename; name == "" {
			name = "untitled"
		}
	}
	var description, mime *string
	if v, ok := params["description"]; ok && len(v) > 0 {
		description = &v[len(v)-1]
	}
	if contentType != "" {
		mime = &contentType
	}
	ctx := r.Context()
	if _, err := s.DB.Exec(ctx, `INSERT INTO audio_track (id, name, description, url, mime_type, file_size, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, name, description, url, mime, file.Size, u.ID); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	t, err := s.track(ctx, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusCreated, t)
}

func (s *Server) updateTrack(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "track_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	name := b.Str("name", true)
	description := b.Str("description", true)
	tags := b.Raw("tags")
	if tags != nil {
		var list []json.RawMessage
		if json.Unmarshal(tags, &list) != nil {
			b.bad("tags", "list_type", "Input should be a valid list")
		}
	}
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.ownTrack(ctx, u, id); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var tagsText *string
	if tags != nil {
		t := string(tags)
		tagsText = &t
	}
	if _, err := s.DB.Exec(ctx, `UPDATE audio_track SET name = coalesce($2, name), description = coalesce($3, description),
		tags = coalesce($4::json, tags) WHERE id = $1`, id, name, description, tagsText); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	t, err := s.track(ctx, id)
	s.answer(w, r, t, err)
}

// Remove — delete_file у Python: удаляет файл по адресу, только внутри /media.
func (m *Media) Remove(url string) {
	marker := m.URLPrefix + "/"
	i := strings.Index(url, marker)
	if url == "" || i < 0 {
		return
	}
	root, err := filepath.Abs(m.Root)
	if err != nil {
		return
	}
	path := filepath.Clean(filepath.Join(root, filepath.FromSlash(url[i+len(marker):])))
	if path == root || !strings.HasPrefix(path, root+string(filepath.Separator)) {
		return
	}
	_ = os.Remove(path)
}

func (s *Server) deleteTrack(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "track_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	t, err := s.ownTrack(ctx, u, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx, `DELETE FROM scene_exposure_audio WHERE audio_track_id = $1`, id); err != nil {
			return struct{}{}, err
		}
		_, err := tx.Exec(ctx, `DELETE FROM audio_track WHERE id = $1`, id)
		return struct{}{}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	// Файл — после базы: не удалилась запись, и трек остаётся живым.
	s.Media.Remove(t.URL)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) exposureLinks(ctx context.Context, exposure uuid.UUID, track *uuid.UUID) ([]audioLinkOut, error) {
	sql := `SELECT a.audio_track_id, a.volume, a.loop, a.fade_in, a.fade_out, a.order_num, a.preset_id, ` + audioCols + `
		FROM scene_exposure_audio a JOIN audio_track t ON t.id = a.audio_track_id WHERE a.scene_exposure_id = $1`
	args := []any{exposure}
	if track != nil {
		sql += ` AND a.audio_track_id = $2`
		args = append(args, *track)
	}
	rows, err := s.DB.Query(ctx, sql+` ORDER BY a.order_num`, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (audioLinkOut, error) {
		var l audioLinkOut
		var tags *string
		var vol, in, outF float64
		dest := []any{&l.AudioTrackID, &vol, &l.Loop, &in, &outF, &l.OrderNum, &l.PresetID}
		err := r.Scan(scanTrack(dest, &l.AudioTrack, &tags)...)
		l.Volume, l.FadeIn, l.FadeOut = pyFloat(vol), pyFloat(in), pyFloat(outF)
		finishTrack(&l.AudioTrack, tags)
		return l, err
	})
	if err != nil {
		return nil, err
	}
	by := map[uuid.UUID][]audioLinkOut{exposure: orEmpty(out)}
	if err := linkPresets(ctx, s.DB, by); err != nil {
		return nil, err
	}
	return by[exposure], nil
}

func (s *Server) exposureAudio(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "exposure_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := s.exposureAccess(r.Context(), u, id, PermRead); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.exposureLinks(r.Context(), id, nil)
	s.answer(w, r, out, err)
}

type exposureAudioIn struct {
	track                   uuid.UUID
	volume, fadeIn, fadeOut float64
	loop                    bool
	order                   int
	preset                  *uuid.UUID
}

func readExposureAudio(r *http.Request) (exposureAudioIn, error) {
	b, err := ReadBody(r)
	if err != nil {
		return exposureAudioIn{}, err
	}
	b.Required("audio_track_id")
	in := exposureAudioIn{}
	if id := b.UUID("audio_track_id"); id != nil {
		in.track = *id
	}
	in.volume = b.Float("volume", 0.5)
	in.loop = b.Bool("loop", true)
	in.fadeIn = b.Float("fade_in", 2.0)
	in.fadeOut = b.Float("fade_out", 2.0)
	in.order = b.Int("order_num", 0)
	in.preset = b.UUID("preset_id")
	return in, b.Err()
}

func (s *Server) addExposureAudio(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	exposure, err := PathID(r, "exposure_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := s.exposureAccess(r.Context(), u, exposure, PermEditPartial); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readExposureAudio(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.track(ctx, in.track); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := presetOfTrack(ctx, s.DB, in.preset, in.track); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO scene_exposure_audio (scene_exposure_id, audio_track_id, volume, loop, fade_in,
			fade_out, order_num, preset_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (scene_exposure_id, audio_track_id) DO UPDATE SET volume = EXCLUDED.volume, loop = EXCLUDED.loop,
			fade_in = EXCLUDED.fade_in, fade_out = EXCLUDED.fade_out, order_num = EXCLUDED.order_num,
			preset_id = EXCLUDED.preset_id`,
		exposure, in.track, in.volume, in.loop, in.fadeIn, in.fadeOut, in.order, in.preset)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.exposureLinks(ctx, exposure, &in.track)
	if err != nil || len(out) == 0 {
		s.answer(w, r, nil, err)
		return
	}
	// Python отвечает 201 и на обновление существующей связи.
	write(w, http.StatusCreated, out[0])
}

func (s *Server) exposureTrackPath(r *http.Request) (uuid.UUID, uuid.UUID, error) {
	exposure, err := PathID(r, "exposure_id")
	if err != nil {
		return exposure, uuid.Nil, err
	}
	track, err := PathID(r, "track_id")
	return exposure, track, err
}

func (s *Server) updateExposureAudio(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	exposure, track, err := s.exposureTrackPath(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := s.exposureAccess(r.Context(), u, exposure, PermEditPartial); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readExposureAudio(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if err := presetOfTrack(ctx, s.DB, in.preset, track); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	tag, err := s.DB.Exec(ctx, `UPDATE scene_exposure_audio SET volume = $3, loop = $4, fade_in = $5, fade_out = $6,
		order_num = $7, preset_id = $8 WHERE scene_exposure_id = $1 AND audio_track_id = $2`,
		exposure, track, in.volume, in.loop, in.fadeIn, in.fadeOut, in.order, in.preset)
	if err == nil && tag.RowsAffected() == 0 {
		err = linkNotFound
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.exposureLinks(ctx, exposure, &track)
	if err == nil && len(out) == 0 {
		err = linkNotFound
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, out[0], nil)
}

func (s *Server) removeExposureAudio(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	exposure, track, err := s.exposureTrackPath(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := s.exposureAccess(r.Context(), u, exposure, PermEditPartial); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	tag, err := s.DB.Exec(r.Context(), `DELETE FROM scene_exposure_audio WHERE scene_exposure_id = $1 AND audio_track_id = $2`,
		exposure, track)
	if err == nil && tag.RowsAffected() == 0 {
		err = linkNotFound
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Локации сценария — /scenarios/{id}/locations (app/routes/locations.py). Дополнительные
// картинки (…/images) остались у Python: клиент их не зовёт.

type mapPoint struct {
	X pyFloat `json:"x"`
	Y pyFloat `json:"y"`
}

type mapObjectOut struct {
	Name             string     `json:"name"`
	NameIsManual     bool       `json:"name_is_manual"`
	SourceLocationID *uuid.UUID `json:"source_location_id"`
	TargetLocationID *uuid.UUID `json:"target_location_id"`
	InternalID       *string    `json:"internal_id"`
	IsShown          *bool      `json:"is_shown"`
	IsFilled         *bool      `json:"is_filled"`
	IsLine           *bool      `json:"is_line"`
	Alpha            *pyFloat   `json:"alpha"`
	Color            *string    `json:"color"`
	PolygonList      []mapPoint `json:"polygon_list"`
	Icon             *string    `json:"icon"`
	IconURL          *string    `json:"icon_url"`
	ID               uuid.UUID  `json:"id"`
}

type locationImage struct {
	URL     any `json:"url"`
	Path    any `json:"path"`
	Caption any `json:"caption"`
}

// locationBase — поля LocationBase у Python.
type locationBase struct {
	ID                    uuid.UUID      `json:"id"`
	Name                  string         `json:"name"`
	Tags                  []string       `json:"tags"`
	DescriptionForMaster  *string        `json:"description_for_master"`
	DescriptionForPlayers *string        `json:"description_for_players"`
	ParentLocationID      *uuid.UUID     `json:"parent_location_id"`
	IsStart               *bool          `json:"is_start"`
	IconURL               *string        `json:"icon_url"`
	MapURL                *string        `json:"map_url"`
	MapWidth              *int           `json:"map_width"`
	MapHeight             *int           `json:"map_height"`
	ExcalidrawMapJSON     map[string]any `json:"excalidraw_map_json"`
	MapGrid               map[string]any `json:"map_grid"` // у модели такого поля нет: всегда null
	ParentLocationName    *string        `json:"parent_location_name"`
}

type locationOut struct {
	locationBase
	CardVersion    *string         `json:"card_version"`
	SourceEntityID *uuid.UUID      `json:"source_entity_id"`
	MapType        *string         `json:"map_type"`
	ImageMapPath   *string         `json:"image_map_path"`
	MapObjects     []mapObjectOut  `json:"map_objects"`
	SceneExposures []exposureOut   `json:"scene_exposures"`
	ExtraImages    []locationImage `json:"extra_images"`
	data           map[string]any
}

type subLocationRef struct {
	ID   *uuid.UUID `json:"id"`
	Name string     `json:"name"`
	Kind *string    `json:"kind"`
}

// locationCard — карточка в редакторе: всё, что перезапишет её сохранение.
type locationCard struct {
	locationOut
	Data         map[string]any   `json:"data"`
	Sublocations []subLocationRef `json:"sublocations"`
}

type locationListItem struct {
	locationBase
	SceneExposures []exposurePreview `json:"scene_exposures"`
}

var locationNotFound = failure{status: http.StatusNotFound, detail: "Локация не найдена"}

const locationColumns = `l.id, l.name, l.tags, l.description_for_master, l.description_for_players, l.parent_location_id,
	l.is_start, l.icon_url, l.map_url, l.map_width, l.map_height, l.excalidraw_map_json::text, p.name`

func scanLocationBase(row pgx.Row, extra ...any) (locationBase, error) {
	var l locationBase
	var excalidraw *string
	err := row.Scan(append([]any{&l.ID, &l.Name, &l.Tags, &l.DescriptionForMaster, &l.DescriptionForPlayers,
		&l.ParentLocationID, &l.IsStart, &l.IconURL, &l.MapURL, &l.MapWidth, &l.MapHeight, &excalidraw,
		&l.ParentLocationName}, extra...)...)
	if err != nil {
		return l, err
	}
	l.IconURL, l.MapURL = httpURL(l.IconURL), httpURL(l.MapURL)
	if excalidraw != nil {
		l.ExcalidrawMapJSON = jsonObject(excalidraw)
	}
	return l, nil
}

func (s *Server) location(ctx context.Context, q querier, scenario, id uuid.UUID) (locationOut, error) {
	var l locationOut
	var mapURL, sh3d, extra, data *string
	base, err := scanLocationBase(q.QueryRow(ctx, `SELECT `+locationColumns+`, l.source_entity_id, l.image_map_path,
		l.sh3d_map_path, l.map_url, l.extra_images::text, l.data::text
		FROM location l LEFT JOIN location p ON p.id = l.parent_location_id
		WHERE l.id = $1 AND l.scenario_id = $2`, id, scenario),
		&l.SourceEntityID, &l.ImageMapPath, &sh3d, &mapURL, &extra, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, locationNotFound
	}
	if err != nil {
		return l, err
	}
	l.locationBase = base
	l.data = jsonObject(data)
	var kind string
	switch {
	case l.ImageMapPath != nil && *l.ImageMapPath != "" || mapURL != nil && *mapURL != "":
		kind = "image"
	case len(l.ExcalidrawMapJSON) > 0:
		kind = "excalidraw"
	case sh3d != nil && *sh3d != "":
		kind = "sh3d"
	}
	if kind != "" {
		l.MapType = &kind
	}
	if extra != nil {
		var list []map[string]any
		if decodeNumbers([]byte(*extra), &list) == nil && list != nil {
			l.ExtraImages = []locationImage{}
			for _, x := range list {
				l.ExtraImages = append(l.ExtraImages, locationImage{URL: x["url"], Path: x["path"], Caption: x["caption"]})
			}
		}
	}
	if l.MapObjects, err = mapObjects(ctx, q, id); err != nil {
		return l, err
	}
	exposures, err := exposuresOf(ctx, q, "location_id", []uuid.UUID{id})
	if err != nil {
		return l, err
	}
	l.SceneExposures = orEmpty(exposures[id])
	return l, nil
}

func mapObjects(ctx context.Context, q querier, location uuid.UUID) ([]mapObjectOut, error) {
	found, err := mapObjectsOf(ctx, q, []uuid.UUID{location})
	return orEmpty(found[location]), err
}

// mapObjectsOf — полигоны карт нескольких локаций, по локации.
func mapObjectsOf(ctx context.Context, q querier, locations []uuid.UUID) (map[uuid.UUID][]mapObjectOut, error) {
	rows, err := q.Query(ctx, `SELECT id, name, name_is_manual, source_location_id, target_location_id, internal_id,
		is_shown, is_filled, is_line, alpha, color, polygon_list::text, icon, icon_url
		FROM map_object_polygon WHERE source_location_id = ANY($1) ORDER BY name, id`, locations)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (mapObjectOut, error) {
		var m mapObjectOut
		var alpha *float64
		var polygon *string
		err := r.Scan(&m.ID, &m.Name, &m.NameIsManual, &m.SourceLocationID, &m.TargetLocationID, &m.InternalID,
			&m.IsShown, &m.IsFilled, &m.IsLine, &alpha, &m.Color, &polygon, &m.Icon, &m.IconURL)
		if alpha != nil {
			a := pyFloat(*alpha)
			m.Alpha = &a
		}
		m.IconURL = httpURL(m.IconURL)
		m.PolygonList = []mapPoint{}
		if polygon != nil {
			var points []struct{ X, Y float64 }
			_ = json.Unmarshal([]byte(*polygon), &points)
			for _, p := range points {
				m.PolygonList = append(m.PolygonList, mapPoint{X: pyFloat(p.X), Y: pyFloat(p.Y)})
			}
		}
		return m, err
	})
	out := map[uuid.UUID][]mapObjectOut{}
	for _, m := range list {
		if m.SourceLocationID != nil {
			out[*m.SourceLocationID] = append(out[*m.SourceLocationID], m)
		}
	}
	return out, err
}

func (s *Server) locationCard(ctx context.Context, q querier, scenario, id uuid.UUID) (locationCard, error) {
	out, err := s.location(ctx, q, scenario, id)
	if err != nil {
		return locationCard{}, err
	}
	card := locationCard{locationOut: out, Data: unwrapped(out.data), Sublocations: []subLocationRef{}}
	rows, err := q.Query(ctx, `SELECT id, name, tags::text FROM location WHERE parent_location_id = $1 AND scenario_id = $2
		ORDER BY name, id`, id, scenario)
	if err != nil {
		return card, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref subLocationRef
		var id uuid.UUID
		var tags *string
		if err := rows.Scan(&id, &ref.Name, &tags); err != nil {
			return card, err
		}
		ref.ID = &id
		if tags != nil {
			ref.Kind = kindOf(tagList(*tags))
		}
		card.Sublocations = append(card.Sublocations, ref)
	}
	return card, rows.Err()
}

func (c locationCard) stamp() (locationCard, error) {
	c.CardVersion = nil
	v, err := fingerprint(c)
	c.CardVersion = &v
	return c, err
}

func (s *Server) locationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /scenarios/{scenario_id}/locations/validate", s.validateLocation)
	mux.HandleFunc("GET /scenarios/{scenario_id}/locations", s.listLocations)
	mux.HandleFunc("GET /scenarios/{scenario_id}/locations/{location_id}", s.getLocation)
	mux.HandleFunc("POST /scenarios/{scenario_id}/locations", s.createLocation)
	mux.HandleFunc("PUT /scenarios/{scenario_id}/locations/{location_id}", s.updateLocation)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/locations/{location_id}", s.deleteLocation)
	mux.HandleFunc("POST /scenarios/{scenario_id}/locations/{location_id}/sublocation-from-map", s.sublocationsFromMap)
}

func (s *Server) listLocations(w http.ResponseWriter, r *http.Request) {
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
	rows, err := s.DB.Query(ctx, `SELECT `+locationColumns+` FROM location l LEFT JOIN location p ON p.id = l.parent_location_id
		WHERE l.scenario_id = $1 ORDER BY l.name OFFSET $2 LIMIT $3`, sc.ID, skip, limit)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (locationListItem, error) {
		base, err := scanLocationBase(r)
		return locationListItem{locationBase: base}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ids := make([]uuid.UUID, len(out))
	for i, l := range out {
		ids[i] = l.ID
	}
	previews, err := exposurePreviews(ctx, s.DB, "location_id", ids)
	for i := range out {
		out[i].SceneExposures = orEmpty(previews[out[i].ID])
	}
	s.answer(w, r, orEmpty(out), err)
}

func (s *Server) getLocation(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "location_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	card, err := s.locationCard(r.Context(), s.DB, sc.ID, id)
	if err == nil {
		card, err = card.stamp()
	}
	s.answer(w, r, card, err)
}

// ── карточка из формы ──────────────────────────────────────────────────────────

type mapObjectIn struct {
	name                      string
	nameIsManual              bool
	target                    *uuid.UUID
	internalID, color, icon   *string
	iconURL                   *string
	isShown, isFilled, isLine bool
	alpha                     float64
	polygon                   []mapPoint
}

type subLocationIn struct {
	id      *uuid.UUID
	name    string
	kind    *string
	hasKind bool
}

type locationInput struct {
	cardFields
	id                  *uuid.UUID
	parent              *uuid.UUID
	isStart             *bool
	mapURL              *string
	mapWidth, mapHeight *int
	excalidraw          map[string]any
	mapGrid             map[string]any
	mapObjects          []mapObjectIn
	sublocations        []subLocationIn
	exposures           []exposureIn
	form                cardForm
}

// objectOrNil — Optional[dict]: не прислали или null — nil.
func objectOrNil(b *Body, name string) map[string]any {
	if b.Raw(name) == nil {
		return nil
	}
	return b.Object(name)
}

func readLocationBody(b *Body) locationInput {
	in := locationInput{cardFields: readCardFields(b)}
	b.Required("description_for_master")
	b.Required("description_for_players")
	in.DescriptionForMaster = b.Str("description_for_master", false)
	in.DescriptionForPlayers = b.Str("description_for_players", false)
	in.id = b.UUID("id")
	in.parent = b.UUID("parent_location_id")
	if b.Raw("is_start") != nil {
		v := b.Bool("is_start", false)
		in.isStart = &v
	}
	in.mapURL = b.URL("map_url")
	in.mapWidth = b.IntOrNil("map_width")
	in.mapHeight = b.IntOrNil("map_height")
	in.excalidraw = objectOrNil(b, "excalidraw_map_json")
	in.mapGrid = objectOrNil(b, "map_grid")
	for _, o := range b.Objects("map_objects") {
		m := mapObjectIn{nameIsManual: o.Bool("name_is_manual", false), target: o.UUID("target_location_id"),
			internalID: o.Str("internal_id", true), icon: o.Str("icon", true), iconURL: o.URL("icon_url"),
			isShown: o.Bool("is_shown", true), isFilled: o.Bool("is_filled", false), isLine: o.Bool("is_line", false),
			alpha: o.Float("alpha", 0.5)}
		for _, f := range []string{"name", "source_location_id", "color", "polygon_list"} {
			o.Required(f)
		}
		if name := o.Str("name", false); name != nil {
			m.name = *name
		}
		o.UUID("source_location_id")
		m.color = o.Str("color", false)
		for _, p := range o.Objects("polygon_list") {
			p.Required("x")
			p.Required("y")
			m.polygon = append(m.polygon, mapPoint{X: pyFloat(p.Float("x", 0)), Y: pyFloat(p.Float("y", 0))})
		}
		in.mapObjects = append(in.mapObjects, m)
	}
	for _, sl := range b.Objects("sublocations") {
		sl.Required("name")
		ref := subLocationIn{id: sl.UUID("id"), hasKind: sl.Has("kind"), kind: sl.Str("kind", true)}
		if name := sl.Str("name", false); name != nil {
			ref.name = *name
		}
		in.sublocations = append(in.sublocations, ref)
	}
	in.exposures = readExposures(b)
	return in
}

func readLocation(r *http.Request) (locationInput, error) {
	form, err := readCardForm(r, "icon_file", "map_file")
	if err != nil {
		return locationInput{}, err
	}
	b, err := form.body()
	if err != nil {
		return locationInput{}, err
	}
	in := readLocationBody(b)
	in.form = form
	return in, b.Err()
}

func (s *Server) validateLocation(w http.ResponseWriter, r *http.Request) {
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
	in := readLocationBody(b)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	res, err := s.check(r.Context(), e.Scenario, "location", in.cardFields)
	s.answer(w, r, res, err)
}

func checkParent(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, parent *uuid.UUID) error {
	if parent == nil {
		return nil
	}
	var found bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM location WHERE id = $1 AND scenario_id = $2)`,
		*parent, scenario).Scan(&found); err != nil {
		return err
	}
	if !found {
		return failure{status: http.StatusNotFound, detail: "Родительская локация не найдена"}
	}
	return nil
}

// checkSublocationKinds — 400, если подлокации дали неизвестный вид или вид, которому не место
// под родителем. Проверяются только новые и изменённые виды.
func checkSublocationKinds(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, parent *uuid.UUID, parentTags []string, subs []subLocationIn) error {
	var explicit []subLocationIn
	for _, sl := range subs {
		if sl.hasKind && sl.kind != nil && *sl.kind != "" {
			explicit = append(explicit, sl)
		}
	}
	if len(explicit) == 0 {
		return nil
	}
	for _, sl := range explicit {
		if canonicalKind(*sl.kind) == "" {
			return errBadRequest("Неизвестный вид местности у подлокации «" + sl.name + "»: " + *sl.kind)
		}
	}
	parentKind := kindOf(parentTags)
	allowed := allowedChildKinds(parentKind)
	current := map[uuid.UUID]*string{}
	if parent != nil {
		rows, err := tx.Query(ctx, `SELECT id, tags::text FROM location WHERE parent_location_id = $1 AND scenario_id = $2`,
			*parent, scenario)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id uuid.UUID
			var tags *string
			if err := rows.Scan(&id, &tags); err != nil {
				rows.Close()
				return err
			}
			if tags != nil {
				current[id] = kindOf(tagList(*tags))
			} else {
				current[id] = nil
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for _, sl := range explicit {
		kind := canonicalKind(*sl.kind)
		if sl.id != nil {
			if cur, ok := current[*sl.id]; ok && cur != nil && *cur == kind {
				continue
			}
		}
		if !slices.Contains(allowed, kind) {
			return errBadRequest("Подлокации «" + sl.name + "» нельзя назначить вид «" + kind +
				"» внутри локации вида «" + pyStr(parentKind) + "»")
		}
	}
	return nil
}

// pyStr — строка или None, как её вставит f-строка Python.
func pyStr(s *string) string {
	if s == nil {
		return "None"
	}
	return *s
}

func (s *Server) syncMapObjects(ctx context.Context, tx pgx.Tx, location uuid.UUID, list []mapObjectIn) error {
	// У объектов карты в карточке нет id: Python каждый раз заводит их заново.
	if _, err := tx.Exec(ctx, `DELETE FROM map_object_polygon WHERE source_location_id = $1`, location); err != nil {
		return err
	}
	for _, m := range list {
		if _, err := tx.Exec(ctx, `INSERT INTO map_object_polygon (id, name, name_is_manual, source_location_id,
			target_location_id, internal_id, is_shown, is_filled, is_line, alpha, color, polygon_list, icon, icon_url)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			uuid.New(), m.name, m.nameIsManual, location, m.target, m.internalID, m.isShown, m.isFilled, m.isLine,
			m.alpha, m.color, jsonText(orEmpty(m.polygon)), m.icon, m.iconURL); err != nil {
			return err
		}
	}
	return nil
}

func syncSublocations(ctx context.Context, tx pgx.Tx, r *http.Request, scenario, parent uuid.UUID, subs []subLocationIn) error {
	var keep []uuid.UUID
	for _, sl := range subs {
		if sl.id != nil {
			keep = append(keep, *sl.id)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE location SET parent_location_id = NULL
		WHERE parent_location_id = $1 AND scenario_id = $2 AND NOT (id = ANY($3))`, parent, scenario, keepList(keep)); err != nil {
		return err
	}
	existing := map[uuid.UUID][]string{}
	rows, err := tx.Query(ctx, `SELECT id, coalesce(tags::text, 'null') FROM location WHERE parent_location_id = $1 AND scenario_id = $2`,
		parent, scenario)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id uuid.UUID
		var tags string
		if err := rows.Scan(&id, &tags); err != nil {
			rows.Close()
			return err
		}
		existing[id] = tagList(tags)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, sl := range subs {
		if sl.id != nil {
			if before, ok := existing[*sl.id]; ok {
				tags := before
				if sl.hasKind {
					tags = withKind(before, sl.kind)
				}
				if _, err := tx.Exec(ctx, `UPDATE location SET name = $2, tags = CASE WHEN $4 THEN $3::json ELSE tags END
					WHERE id = $1`, *sl.id, sl.name, jsonText(tags), sl.hasKind); err != nil {
					return err
				}
				if sl.hasKind {
					if err := FrontTags(ctx, tx, scenario, FrontLocation, *sl.id, before, tags); err != nil {
						return err
					}
				}
				continue
			}
		}
		id := uuid.New()
		if sl.id != nil {
			id = *sl.id // id заведён клиентом заранее, в базе его ещё нет
		}
		tags, err := NewTags(ctx, tx, r, scenario, withKind(nil, sl.kind))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO location (id, name, description_for_master, description_for_players,
			parent_location_id, scenario_id, tags, is_shown, is_start) VALUES ($1, $2, '', '', $3, $4, $5, false, false)`,
			id, sl.name, parent, scenario, jsonText(tags)); err != nil {
			return err
		}
		if err := FrontTags(ctx, tx, scenario, FrontLocation, id, nil, tags); err != nil {
			return err
		}
	}
	return nil
}

// withMapGrid — сетка карты живёт в data, но правила её не знают и выбрасывают.
func withMapGrid(data map[string]any, grid any) map[string]any {
	if grid == nil {
		return data
	}
	out := map[string]any{}
	for k, v := range data {
		out[k] = v
	}
	out["map_grid"] = grid
	return out
}

func checkedTags(res upsertResult, sent []string) []string {
	if res.Result != nil && len(res.Result.Tags) > 0 {
		return res.Result.Tags
	}
	return sent
}

func (s *Server) createLocation(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readLocation(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	res, err := s.check(ctx, e.Scenario, "location", in.cardFields)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !res.OK && !in.Force {
		s.answer(w, r, withObject(res, "location", nil), nil)
		return
	}
	sc := e.Scenario.ID
	out, err := inTx(ctx, s, func(tx pgx.Tx) (locationOut, error) {
		if err := checkParent(ctx, tx, sc, in.parent); err != nil {
			return locationOut{}, err
		}
		if err := checkSublocationKinds(ctx, tx, sc, nil, checkedTags(res, in.Tags), in.sublocations); err != nil {
			return locationOut{}, err
		}
		id := uuid.New()
		if in.id != nil {
			id = *in.id
		}
		tags, err := NewTags(ctx, tx, r, sc, res.Result.Tags)
		if err != nil {
			return locationOut{}, err
		}
		icon, err := s.image(in.form, "icon_file", "location/icon", id, in.IconURL)
		if err != nil {
			return locationOut{}, err
		}
		mapURL, err := s.image(in.form, "map_file", "location/map", id, in.mapURL)
		if err != nil {
			return locationOut{}, err
		}
		isStart := false
		if in.isStart != nil {
			isStart = *in.isStart
		}
		var grid any
		if in.mapGrid != nil {
			grid = in.mapGrid
		}
		var excalidraw any
		if in.excalidraw != nil {
			excalidraw = jsonText(in.excalidraw)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO location (id, scenario_id, name, description_for_master,
			description_for_players, parent_location_id, is_start, icon_url, map_url, map_width, map_height,
			excalidraw_map_json, data, tags, is_shown) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, false)`,
			id, sc, in.Name, in.DescriptionForMaster, in.DescriptionForPlayers, in.parent, isStart, icon, mapURL,
			in.mapWidth, in.mapHeight, excalidraw, jsonText(withMapGrid(res.Result.Data, grid)), jsonOrNull(tags)); err != nil {
			return locationOut{}, err
		}
		if err := FrontTags(ctx, tx, sc, FrontLocation, id, nil, tags); err != nil {
			return locationOut{}, err
		}
		if err := s.saveLocationParts(ctx, tx, r, sc, id, in); err != nil {
			return locationOut{}, err
		}
		return s.location(ctx, tx, sc, id)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, e.Scenario, []string{"locations", "scenes"}, nil)
	s.answer(w, r, withObject(res, "location", out), nil)
}

// saveLocationParts — карта, подлокации и заготовки сцен из карточки, плюс отметка правки.
func (s *Server) saveLocationParts(ctx context.Context, tx pgx.Tx, r *http.Request, sc, id uuid.UUID, in locationInput) error {
	if err := s.syncMapObjects(ctx, tx, id, in.mapObjects); err != nil {
		return err
	}
	if err := syncSublocations(ctx, tx, r, sc, id, in.sublocations); err != nil {
		return err
	}
	if err := syncExposures(ctx, tx, r, sc, "location_id", id, in.exposures); err != nil {
		return err
	}
	return TouchEdited(ctx, tx, sc)
}

func (s *Server) updateLocation(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "location_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc := e.Scenario.ID
	var exists bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM location WHERE id = $1 AND scenario_id = $2)`, id, sc).
		Scan(&exists); err != nil || !exists {
		if err == nil {
			err = locationNotFound
		}
		s.answer(w, r, nil, err)
		return
	}
	in, err := readLocation(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var res upsertResult
	out, err := inTx(ctx, s, func(tx pgx.Tx) (*locationOut, error) {
		cur, err := s.locationCard(ctx, tx, sc, id)
		if err != nil {
			return nil, err
		}
		if err := checkCard(cur, in.CardVersion); err != nil {
			return nil, err
		}
		if res, err = s.check(ctx, e.Scenario, "location", in.cardFields); err != nil {
			return nil, err
		}
		if !res.OK && !in.Force {
			return nil, nil
		}
		if err := checkParent(ctx, tx, sc, in.parent); err != nil {
			return nil, err
		}
		if err := checkSublocationKinds(ctx, tx, sc, &id, checkedTags(res, in.Tags), in.sublocations); err != nil {
			return nil, err
		}
		// Прочие поля меняются, только если их прислали не пустыми (exclude_none у Python).
		var grid any
		if in.mapGrid != nil {
			grid = in.mapGrid
		} else if g, ok := cur.data["map_grid"]; ok && g != nil {
			grid = g
		}
		icon, err := s.image(in.form, "icon_file", "location/icon", id, in.IconURL)
		if err != nil {
			return nil, err
		}
		mapURL, err := s.image(in.form, "map_file", "location/map", id, in.mapURL)
		if err != nil {
			return nil, err
		}
		var excalidraw any
		if in.excalidraw != nil {
			excalidraw = jsonText(in.excalidraw)
		}
		tags := res.Result.Tags
		if _, err := tx.Exec(ctx, `UPDATE location SET name = $2,
			description_for_master = coalesce($3, description_for_master),
			description_for_players = coalesce($4, description_for_players),
			parent_location_id = coalesce($5, parent_location_id),
			is_start = coalesce($6, is_start),
			map_width = coalesce($7, map_width), map_height = coalesce($8, map_height),
			excalidraw_map_json = coalesce($9::json, excalidraw_map_json),
			icon_url = $10, map_url = $11, data = $12, tags = $13 WHERE id = $1`,
			id, in.Name, in.DescriptionForMaster, in.DescriptionForPlayers, in.parent, in.isStart,
			in.mapWidth, in.mapHeight, excalidraw, icon, mapURL,
			jsonText(withMapGrid(res.Result.Data, grid)), jsonText(tags)); err != nil {
			return nil, err
		}
		if err := FrontTags(ctx, tx, sc, FrontLocation, id, cur.Tags, tags); err != nil {
			return nil, err
		}
		if err := s.saveLocationParts(ctx, tx, r, sc, id, in); err != nil {
			return nil, err
		}
		fresh, err := s.locationCard(ctx, tx, sc, id)
		if err != nil {
			return nil, err
		}
		stamped, err := fresh.stamp()
		res.CardVersion = stamped.CardVersion
		out := fresh.locationOut
		out.CardVersion = nil
		return &out, err
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if out == nil {
		s.answer(w, r, withObject(res, "location", nil), nil)
		return
	}
	s.notify(ctx, e.Scenario, []string{"locations", "scenes"}, nil)
	s.answer(w, r, withObject(res, "location", out), nil)
}

func (s *Server) deleteLocation(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "location_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		var source *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT source_entity_id FROM location WHERE id = $1 AND scenario_id = $2`,
			id, e.Scenario.ID).Scan(&source)
		if errors.Is(err, pgx.ErrNoRows) {
			return struct{}{}, locationNotFound
		}
		if err != nil {
			return struct{}{}, err
		}
		// В идущей игре: копию заготовки и локацию открытой сцены не удалить.
		if err := launchedDeletable(e.Scenario, source); err != nil {
			return struct{}{}, err
		}
		if err := s.notInPlay(ctx, e.Scenario, &id, nil); err != nil {
			return struct{}{}, err
		}
		obstacles, err := ownerObstacles(ctx, tx, "location_id", id)
		if err != nil {
			return struct{}{}, err
		}
		// Как SQLAlchemy: вложенные места, ведущие сюда объекты карт и персонажи отвязываются.
		for _, sql := range []string{
			`UPDATE location SET parent_location_id = NULL WHERE parent_location_id = $1`,
			`UPDATE map_object_polygon SET target_location_id = NULL WHERE target_location_id = $1`,
			`UPDATE player_character SET location_id = NULL WHERE location_id = $1`,
			`DELETE FROM location WHERE id = $1`,
		} {
			if _, err := tx.Exec(ctx, sql, id); err != nil {
				return struct{}{}, err
			}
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
	s.notify(ctx, e.Scenario, []string{"locations"}, &id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) sublocationsFromMap(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "location_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc := e.Scenario.ID
	var exists bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM location WHERE id = $1 AND scenario_id = $2)`, id, sc).
		Scan(&exists); err != nil || !exists {
		if err == nil {
			err = locationNotFound
		}
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	type item struct{ name, master, players string }
	var items []item
	b.Required("items")
	for _, x := range b.Objects("items") {
		x.Required("name")
		x.Required("polygon")
		for _, p := range x.Objects("polygon") {
			p.Required("x")
			p.Required("y")
			p.Float("x", 0)
			p.Float("y", 0)
		}
		x.Str("map_key", true)
		x.Str("color", true)
		it := item{master: deref(x.Str("description_for_master", true)), players: deref(x.Str("description_for_players", true))}
		if name := x.Str("name", false); name != nil {
			it.name = *name
		}
		items = append(items, it)
	}
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	created, err := inTx(ctx, s, func(tx pgx.Tx) ([]locationOut, error) {
		var out []locationOut
		for _, it := range items {
			child := uuid.New()
			tags, err := NewTags(ctx, tx, r, sc, []string{})
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO location (id, name, description_for_master, description_for_players,
				parent_location_id, scenario_id, tags, is_shown, is_start) VALUES ($1, $2, $3, $4, $5, $6, $7, false, false)`,
				child, it.name, it.master, it.players, id, sc, jsonText(tags)); err != nil {
				return nil, err
			}
			if err := FrontTags(ctx, tx, sc, FrontLocation, child, nil, tags); err != nil {
				return nil, err
			}
			loc, err := s.location(ctx, tx, sc, child)
			if err != nil {
				return nil, err
			}
			out = append(out, loc)
		}
		return orEmpty(out), TouchEdited(ctx, tx, sc)
	})
	e.Release()
	s.answer(w, r, map[string]any{"created": created}, err)
}

// ── виды местности (app/constants/location_kinds.py) ───────────────────────────

const kindPrefix = "loc:"

var locationKinds = []string{"world", "region", "city", "wilds", "dungeon", "district", "building", "room"}

var kindChildren = map[string][]string{
	"world":    {"region"},
	"region":   {"city", "wilds", "dungeon"},
	"city":     {"district", "building", "dungeon"},
	"wilds":    {"city", "building", "dungeon"},
	"dungeon":  {"room"},
	"district": {"building"},
	"building": {"room", "dungeon"},
	"room":     {},
}

var legacyKinds = map[string]string{
	"continent": "region", "ocean": "region", "island": "region", "country": "region",
	"wilderness": "wilds", "forest": "wilds", "mountains": "wilds", "village": "city",
	"street": "district", "tavern": "building", "ship": "building", "apartment": "room",
	"other": "",
}

// canonicalKind — нынешний id вида (старые переводятся); "" — вида нет или он упразднён.
func canonicalKind(kind string) string {
	if slices.Contains(locationKinds, kind) {
		return kind
	}
	return legacyKinds[kind]
}

func kindOf(tags []string) *string {
	for _, t := range tags {
		if rest, ok := strings.CutPrefix(t, kindPrefix); ok {
			if k := canonicalKind(rest); k != "" {
				return &k
			}
		}
	}
	return nil
}

func kindDescendants(kind string, seen []string, out map[string]bool) {
	for _, child := range kindChildren[kind] {
		if slices.Contains(seen, child) {
			continue
		}
		out[child] = true
		kindDescendants(child, append(slices.Clone(seen), kind), out)
	}
}

// allowedChildKinds — что можно поставить внутрь: тот же вид и все потомки; без вида — любые.
func allowedChildKinds(parent *string) []string {
	if parent == nil || canonicalKind(*parent) == "" {
		return locationKinds
	}
	p := canonicalKind(*parent)
	desc := map[string]bool{}
	kindDescendants(p, nil, desc)
	var out []string
	for _, k := range locationKinds {
		if k == p || desc[k] {
			out = append(out, k)
		}
	}
	return out
}

// withKind — теги без прежнего вида плюс новый, если он известен.
func withKind(tags []string, kind *string) []string {
	out := []string{}
	for _, t := range tags {
		if !strings.HasPrefix(t, kindPrefix) {
			out = append(out, t)
		}
	}
	if kind != nil {
		if k := canonicalKind(*kind); k != "" {
			out = append(out, kindPrefix+k)
		}
	}
	return out
}

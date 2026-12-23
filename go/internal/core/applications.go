package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Заявки игрока — app/routes/applications.py: список, карточка, создание, отправка и отзыв,
// удаление, ответ мастеру, пожелания по предметам и проверка данных правилами. Правка и фото
// разносят новое фото по открытым лобби через сокет Python — они переедут вместе с лобби.

var (
	applicationNotFound = failure{status: http.StatusNotFound, detail: "Заявка не найдена"}
	itemRequestNotFound = failure{status: http.StatusNotFound, detail: "Пожелание не найдено"}
)

func (s *Server) applicationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /applications", s.listApplications)
	mux.HandleFunc("POST /applications", s.createApplication)
	mux.HandleFunc("GET /applications/reviewers", s.applicationReviewers)
	mux.HandleFunc("POST /applications/validate", s.validateApplication)
	mux.HandleFunc("GET /applications/{application_id}", s.getApplication)
	mux.HandleFunc("POST /applications/{application_id}/submit", s.submitApplication)
	mux.HandleFunc("POST /applications/{application_id}/withdraw", s.withdrawApplication)
	mux.HandleFunc("DELETE /applications/{application_id}", s.deleteApplication)
	mux.HandleFunc("POST /applications/{application_id}/reviews", s.playerReview)
	mux.HandleFunc("POST /applications/{application_id}/item-requests", s.createItemRequest)
	// /applications/{id}/item-requests/{id} и /applications/by-character/{id}/photos пересекаются:
	// разбираем сами, первым — фото, как у Python.
	mux.HandleFunc("PUT /applications/{application_id}/{what}/{request_id}", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.PathValue("application_id") == "by-character" && r.PathValue("request_id") == "photos":
			r.SetPathValue("character_id", r.PathValue("what"))
			s.characterPhotos(w, r)
		case r.PathValue("what") == "item-requests":
			s.updateItemRequest(w, r)
		default:
			s.toPython(w, r)
		}
	})
	mux.HandleFunc("DELETE /applications/{application_id}/item-requests/{request_id}", s.deleteItemRequest)
}

// ── ответ ─────────────────────────────────────────────────────────────────────

type authorOut struct {
	ID       uuid.UUID `json:"id"`
	FullName *string   `json:"full_name"`
	IconURL  *string   `json:"icon_url"`
}

type applicationListOut struct {
	ID                uuid.UUID       `json:"id"`
	RuleIDStr         string          `json:"rule_id_str"`
	Name              string          `json:"name"`
	ShortDesc         *string         `json:"short_desc"`
	Status            string          `json:"status"`
	IconURL           *string         `json:"icon_url"`
	Tags              json.RawMessage `json:"tags"`
	PlayerCharacterID *uuid.UUID      `json:"player_character_id"`
	CreatedAt         pyTime          `json:"created_at"`
	UpdatedAt         pyTime          `json:"updated_at"`
	SubmittedAt       *pyTime         `json:"submitted_at"`
	ReviewerID        *uuid.UUID      `json:"reviewer_id"`
	Reviewer          *authorOut      `json:"reviewer"`
	User              *authorOut      `json:"user,omitempty"`
	userID            uuid.UUID
}

type reviewOut struct {
	ID            uuid.UUID       `json:"id"`
	ApplicationID uuid.UUID       `json:"application_id"`
	Author        *authorOut      `json:"author"`
	StatusSetTo   string          `json:"status_set_to"`
	Comment       *string         `json:"comment"`
	ProposedData  json.RawMessage `json:"proposed_data"`
	IsPlayerNote  bool            `json:"is_player_note"`
	CreatedAt     pyTime          `json:"created_at"`
}

type itemRequestOut struct {
	ID              uuid.UUID  `json:"id"`
	ApplicationID   uuid.UUID  `json:"application_id"`
	RequestedItemID *uuid.UUID `json:"requested_item_id"`
	RequestedName   *string    `json:"requested_name"`
	PlayerComment   *string    `json:"player_comment"`
	Status          string     `json:"status"`
	MasterComment   *string    `json:"master_comment"`
	DecidedAt       *pyTime    `json:"decided_at"`
	CreatedAt       pyTime     `json:"created_at"`
}

type grantedItemBrief struct {
	ID                    uuid.UUID `json:"id"`
	Name                  string    `json:"name"`
	IconURL               *string   `json:"icon_url"`
	DescriptionForPlayers *string   `json:"description_for_players"`
}

type grantedItemOut struct {
	ID            uuid.UUID         `json:"id"`
	ApplicationID uuid.UUID         `json:"application_id"`
	ItemID        uuid.UUID         `json:"item_id"`
	Item          *grantedItemBrief `json:"item"`
	ItemRequestID *uuid.UUID        `json:"item_request_id"`
	MasterComment *string           `json:"master_comment"`
	GrantedAt     pyTime            `json:"granted_at"`
	GrantedByID   *uuid.UUID        `json:"granted_by_id"`
}

type applicationOut struct {
	applicationListOut
	Story         *string          `json:"story"`
	Data          json.RawMessage  `json:"data"`
	ImgURL        *string          `json:"img_url"`
	PlayerComment *string          `json:"player_comment"`
	ItemsWish     *string          `json:"items_wish"`
	Reviews       []reviewOut      `json:"reviews"`
	ItemRequests  []itemRequestOut `json:"item_requests"`
	GrantedItems  []grantedItemOut `json:"granted_items"`
}

// author — краткая карточка человека; nil, если его нет.
func (s *Server) author(ctx context.Context, id *uuid.UUID) (*authorOut, error) {
	if id == nil {
		return nil, nil
	}
	a := authorOut{}
	err := s.DB.QueryRow(ctx, `SELECT id, full_name, icon_url FROM "user" WHERE id = $1`, *id).Scan(&a.ID, &a.FullName, &a.IconURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

// jsonOrNil — колонка json как есть; null у pydantic — None.
func jsonOrNil(raw string) json.RawMessage {
	if raw == "" {
		raw = "null"
	}
	return json.RawMessage(raw)
}

const applicationListCols = `a.id, a.rule_id_str, a.name, a.short_desc, a.status::text, a.icon_url, coalesce(a.tags::text, 'null'),
	a.player_character_id, a.created_at, a.updated_at, a.submitted_at, a.reviewer_id, a.user_id`

func scanApplicationList(row pgx.Row, extra ...any) (applicationListOut, error) {
	var a applicationListOut
	var tags string
	var created, updated time.Time
	var submitted *time.Time
	dest := append([]any{&a.ID, &a.RuleIDStr, &a.Name, &a.ShortDesc, &a.Status, &a.IconURL, &tags, &a.PlayerCharacterID,
		&created, &updated, &submitted, &a.ReviewerID, &a.userID}, extra...)
	err := row.Scan(dest...)
	a.Tags, a.CreatedAt, a.UpdatedAt, a.SubmittedAt = jsonOrNil(tags), pyTime(created), pyTime(updated), pyTimeOrNil(submitted)
	return a, err
}

// application — заявка целиком, как _stmt_full; owner — только своя (иначе 404), nil — любая.
func (s *Server) application(ctx context.Context, id uuid.UUID, owner *uuid.UUID) (applicationOut, error) {
	var a applicationOut
	var data string
	var err error
	a.applicationListOut, err = scanApplicationList(s.DB.QueryRow(ctx, `SELECT `+applicationListCols+`,
			a.story, coalesce(a.data::text, 'null'), a.img_url, a.player_comment, a.items_wish
		FROM character_application a WHERE a.id = $1`, id), &a.Story, &data, &a.ImgURL, &a.PlayerComment, &a.ItemsWish)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != nil && a.userID != *owner) {
		return a, applicationNotFound
	}
	if err != nil {
		return a, err
	}
	a.Data = jsonOrNil(data)
	if a.Reviewer, err = s.author(ctx, a.ReviewerID); err != nil {
		return a, err
	}
	if a.Reviews, err = s.reviews(ctx, `WHERE application_id = $1 ORDER BY created_at`, id); err != nil {
		return a, err
	}
	if a.ItemRequests, err = s.itemRequests(ctx, `WHERE application_id = $1`, id); err != nil {
		return a, err
	}
	rows, err := s.DB.Query(ctx, `SELECT g.id, g.application_id, g.item_id, g.item_request_id, g.master_comment, g.granted_at,
			g.granted_by_id
		FROM character_application_item g WHERE g.application_id = $1`, id)
	if err != nil {
		return a, err
	}
	granted, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (grantedItemOut, error) {
		var g grantedItemOut
		var at time.Time
		err := r.Scan(&g.ID, &g.ApplicationID, &g.ItemID, &g.ItemRequestID, &g.MasterComment, &at, &g.GrantedByID)
		g.GrantedAt = pyTime(at)
		return g, err
	})
	if err != nil {
		return a, err
	}
	for i := range granted {
		b := grantedItemBrief{}
		err := s.DB.QueryRow(ctx, `SELECT id, name, icon_url, description_for_players FROM game_item WHERE id = $1`, granted[i].ItemID).
			Scan(&b.ID, &b.Name, &b.IconURL, &b.DescriptionForPlayers)
		if err == nil {
			granted[i].Item = &b
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return a, err
		}
	}
	a.GrantedItems = orEmpty(granted)
	return a, nil
}

func (s *Server) reviews(ctx context.Context, where string, args ...any) ([]reviewOut, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, application_id, author_id, status_set_to::text, comment,
			coalesce(proposed_data::text, 'null'), is_player_note, created_at FROM application_review `+where, args...)
	if err != nil {
		return nil, err
	}
	type withAuthor struct {
		reviewOut
		authorID *uuid.UUID
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (withAuthor, error) {
		var v withAuthor
		var proposed string
		var at time.Time
		err := r.Scan(&v.ID, &v.ApplicationID, &v.authorID, &v.StatusSetTo, &v.Comment, &proposed, &v.IsPlayerNote, &at)
		v.ProposedData, v.CreatedAt = jsonOrNil(proposed), pyTime(at)
		return v, err
	})
	if err != nil {
		return nil, err
	}
	out := make([]reviewOut, len(list))
	for i, v := range list {
		if v.Author, err = s.author(ctx, v.authorID); err != nil {
			return nil, err
		}
		out[i] = v.reviewOut
	}
	return out, nil
}

func (s *Server) itemRequests(ctx context.Context, where string, args ...any) ([]itemRequestOut, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, application_id, requested_item_id, requested_name, player_comment, status::text,
			master_comment, decided_at, created_at FROM application_item_request `+where, args...)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (itemRequestOut, error) {
		var q itemRequestOut
		var decided *time.Time
		var at time.Time
		err := r.Scan(&q.ID, &q.ApplicationID, &q.RequestedItemID, &q.RequestedName, &q.PlayerComment, &q.Status,
			&q.MasterComment, &decided, &at)
		q.DecidedAt, q.CreatedAt = pyTimeOrNil(decided), pyTime(at)
		return q, err
	})
	return orEmpty(list), err
}

// ── ручки ─────────────────────────────────────────────────────────────────────

func (s *Server) listApplications(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	skip, limit := q.Int("skip", 0), q.Int("limit", 50)
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	where, args := `a.user_id = $1`, []any{u.ID, skip, limit}
	if rule := r.URL.Query().Get("rule_id_str"); rule != "" {
		where += ` AND a.rule_id_str = $4`
		args = append(args, rule)
	}
	rows, err := s.DB.Query(ctx, `SELECT `+applicationListCols+` FROM character_application a WHERE `+where+`
		ORDER BY a.updated_at DESC OFFSET $2 LIMIT $3`, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (applicationListOut, error) { return scanApplicationList(r) })
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for i := range list {
		if list[i].Reviewer, err = s.author(ctx, list[i].ReviewerID); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	s.answer(w, r, orEmpty(list), nil)
}

func (s *Server) applicationReviewers(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Who(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT id, full_name, icon_url FROM "user"
		WHERE can_be_master IS true AND is_active IS true ORDER BY full_name LIMIT 100`)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (authorOut, error) {
		var a authorOut
		return a, r.Scan(&a.ID, &a.FullName, &a.IconURL)
	})
	s.answer(w, r, orEmpty(out), err)
}

// ownApplication — своя заявка из пути.
func (s *Server) ownApplication(w http.ResponseWriter, r *http.Request) (User, applicationOut, error) {
	u, err := s.Who(w, r)
	if err != nil {
		return u, applicationOut{}, err
	}
	id, err := PathID(r, "application_id")
	if err != nil {
		return u, applicationOut{}, err
	}
	a, err := s.application(r.Context(), id, &u.ID)
	return u, a, err
}

func (s *Server) getApplication(w http.ResponseWriter, r *http.Request) {
	_, a, err := s.ownApplication(w, r)
	s.answer(w, r, a, err)
}

func badRequest(detail string) error { return failure{status: http.StatusBadRequest, detail: detail} }

// setApplicationStatus — смена статуса своей заявки с проверкой, из каких статусов можно.
func (s *Server) setApplicationStatus(w http.ResponseWriter, r *http.Request, allowed []string, refuse func(string) string,
	set string) {
	u, a, err := s.ownApplication(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ok := false
	for _, st := range allowed {
		ok = ok || a.Status == st
	}
	if !ok {
		s.answer(w, r, nil, badRequest(refuse(a.Status)))
		return
	}
	ctx := r.Context()
	submitted := ""
	if set == "submitted" {
		submitted = ", submitted_at = now()"
	}
	if _, err := s.DB.Exec(ctx, `UPDATE character_application SET status = $2::applicationstatus, updated_at = now()`+submitted+`
		WHERE id = $1`, a.ID, set); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.application(ctx, a.ID, &u.ID)
	s.answer(w, r, out, err)
}

func (s *Server) submitApplication(w http.ResponseWriter, r *http.Request) {
	s.setApplicationStatus(w, r, []string{"draft", "needs_changes"},
		func(st string) string {
			return "Нельзя отправить заявку в статусе «ApplicationStatus." + st + "»"
		}, "submitted")
}

func (s *Server) withdrawApplication(w http.ResponseWriter, r *http.Request) {
	s.setApplicationStatus(w, r, []string{"submitted"},
		func(string) string {
			return "Отозвать можно только заявку в статусе «submitted»"
		}, "draft")
}

func (s *Server) deleteApplication(w http.ResponseWriter, r *http.Request) {
	_, a, err := s.ownApplication(w, r)
	if err == nil && a.Status != "draft" && a.Status != "rejected" {
		err = badRequest("Удалить можно только черновик или отклонённую заявку")
	}
	if err == nil {
		_, err = s.DB.Exec(r.Context(), `DELETE FROM character_application WHERE id = $1`, a.ID)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) playerReview(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "application_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("comment")
	comment := b.Str("comment", false)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	a, err := s.application(ctx, id, &u.ID)
	if err == nil && a.Status != "needs_changes" {
		err = badRequest("Ответить можно только при статусе «needs_changes»")
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	review := uuid.New()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx, `INSERT INTO application_review (id, application_id, author_id, status_set_to, comment,
				is_player_note, created_at) VALUES ($1, $2, $3, $4::applicationstatus, $5, true, now())`,
			review, a.ID, u.ID, a.Status, *comment); err != nil {
			return struct{}{}, err
		}
		_, err := tx.Exec(ctx, `UPDATE character_application SET updated_at = now() WHERE id = $1`, a.ID)
		return struct{}{}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list, err := s.reviews(ctx, `WHERE id = $1`, review)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusCreated, list[0])
}

// editableForItems — пожелания меняются только в черновике и на доработке.
func editableForItems(status string) bool { return status == "draft" || status == "needs_changes" }

func (s *Server) createItemRequest(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "application_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	item := b.UUID("requested_item_id")
	name, comment := b.Str("requested_name", true), b.Str("player_comment", true)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	a, err := s.application(ctx, id, &u.ID)
	if err == nil && !editableForItems(a.Status) {
		err = badRequest("Нельзя добавить пожелание в текущем статусе")
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	req := uuid.New()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx, `INSERT INTO application_item_request (id, application_id, requested_item_id, requested_name,
				player_comment, status, created_at) VALUES ($1, $2, $3, $4, $5, 'pending', now())`,
			req, a.ID, item, name, comment); err != nil {
			return struct{}{}, err
		}
		_, err := tx.Exec(ctx, `UPDATE character_application SET updated_at = now() WHERE id = $1`, a.ID)
		return struct{}{}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list, err := s.itemRequests(ctx, `WHERE id = $1`, req)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusCreated, list[0])
}

// requestFromPath — своя заявка и id пожелания из пути.
func (s *Server) requestFromPath(w http.ResponseWriter, r *http.Request) (User, uuid.UUID, uuid.UUID, error) {
	u, err := s.Who(w, r)
	if err != nil {
		return u, uuid.Nil, uuid.Nil, err
	}
	app, err := PathID(r, "application_id")
	if err != nil {
		return u, app, uuid.Nil, err
	}
	req, err := PathID(r, "request_id")
	return u, app, req, err
}

func (s *Server) updateItemRequest(w http.ResponseWriter, r *http.Request) {
	u, app, req, err := s.requestFromPath(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	name, comment := b.Str("requested_name", true), b.Str("player_comment", true)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.application(ctx, app, &u.ID); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	tag, err := s.DB.Exec(ctx, `UPDATE application_item_request SET requested_name = coalesce($3, requested_name),
		player_comment = coalesce($4, player_comment) WHERE id = $1 AND application_id = $2`, req, app, name, comment)
	if err == nil && tag.RowsAffected() == 0 {
		err = itemRequestNotFound
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list, err := s.itemRequests(ctx, `WHERE id = $1`, req)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, list[0], nil)
}

func (s *Server) deleteItemRequest(w http.ResponseWriter, r *http.Request) {
	u, app, req, err := s.requestFromPath(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	a, err := s.application(ctx, app, &u.ID)
	if err == nil && !editableForItems(a.Status) {
		err = badRequest("Нельзя удалить пожелание в текущем статусе")
	}
	if err == nil {
		_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
			tag, err := tx.Exec(ctx, `DELETE FROM application_item_request WHERE id = $1 AND application_id = $2`, req, app)
			if err == nil && tag.RowsAffected() == 0 {
				return struct{}{}, itemRequestNotFound
			}
			if err != nil {
				return struct{}{}, err
			}
			_, err = tx.Exec(ctx, `UPDATE character_application SET updated_at = now() WHERE id = $1`, app)
			return struct{}{}, err
		})
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// validateApplication — проверка данных персонажа правилами без заявки. Ответ — ValidateResult:
// issues как их отдали правила, data всегда null (Python кладёт result в поле, которого у схемы нет).
func (s *Server) validateApplication(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Who(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := parseBody(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("rule_id_str")
	b.Required("name")
	rule := b.Str("rule_id_str", false)
	b.Str("name", false)
	data := b.Object("data")
	tags := b.Strs("tags")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if *rule == "" {
		// Пустые правила Python ищет у сценария, которого нет, — пусть отвечает сам.
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
		s.toPython(w, r)
		return
	}
	system, err := checkedRule(rule)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	res, err := s.Rules.CheckCard(r.Context(), system, "character", EntityPayload{Data: data, Tags: tags})
	s.answer(w, r, map[string]any{"ok": res.OK, "issues": res.Issues, "data": nil}, err)
}

const applicationCharacterTag = "application_character"

// requireMasterReviewer — проверяющим может быть только действующий мастер.
func (s *Server) requireMasterReviewer(ctx context.Context, id *uuid.UUID) error {
	if id == nil {
		return nil
	}
	var master, active *bool
	err := s.DB.QueryRow(ctx, `SELECT can_be_master, is_active FROM "user" WHERE id = $1`, *id).Scan(&master, &active)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (master == nil || !*master || (active != nil && !*active))) {
		return badRequest("Проверяющим может быть только мастер")
	}
	return err
}

func (s *Server) createApplication(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("name")
	b.Required("rule_id_str")
	name := b.Str("name", false)
	shortDesc, story := b.Str("short_desc", true), b.Str("story", true)
	b.URL("icon_url")
	b.URL("img_url")
	tags := b.Strs("tags")
	data := "{}"
	if raw, ok := b.fields["data"]; ok {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			b.bad("data", "dict_type", "Input should be a valid dictionary")
		} else if len(obj) > 0 {
			data = string(raw)
		}
	}
	rule := b.Str("rule_id_str", false)
	comment, wish := b.Str("player_comment", true), b.Str("items_wish", true)
	reviewer := b.UUID("reviewer_id")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if err := s.requireMasterReviewer(ctx, reviewer); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	appTags := "null" // None в колонке JSON у SQLAlchemy — JSON null
	if tags != nil {
		appTags = jsonText(tags)
	}
	characterTags := append([]string{}, tags...)
	if !slices.Contains(characterTags, applicationCharacterTag) {
		characterTags = append(characterTags, applicationCharacterTag)
	}
	id, character := uuid.New(), uuid.New()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx, `INSERT INTO player_character (id, name, short_desc, story, tags, data)
			VALUES ($1, $2, $3, $4, $5, $6::json)`, character, *name, shortDesc, story, jsonText(characterTags), data); err != nil {
			return struct{}{}, err
		}
		now := time.Now().UTC()
		_, err := tx.Exec(ctx, `INSERT INTO character_application (id, user_id, reviewer_id, rule_id_str, name, short_desc, story,
				tags, data, player_comment, items_wish, status, created_at, updated_at, is_result_snapshot, player_character_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::json, $9::json, $10, $11, 'draft', $12, $12, false, $13)`,
			id, u.ID, reviewer, *rule, *name, shortDesc, story, appTags, data, comment, wish, now, character)
		return struct{}{}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.application(ctx, id, &u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusCreated, out)
}

// ── сторона мастера ───────────────────────────────────────────────────────────

// Заявки мастера — app/routes/master_applications.py: список, карточка, решение по заявке и по
// пожеланию, проверка данных. Правка мастером, выдача и изъятие предметов и одобрение с созданием
// персонажа пока у Python.

var applicationStatuses = []string{"draft", "submitted", "in_review", "needs_changes", "approved", "rejected"}

var reviewTransitions = map[string][]string{
	"submitted":     {"in_review", "needs_changes", "approved", "rejected"},
	"in_review":     {"needs_changes", "approved", "rejected"},
	"needs_changes": {"in_review", "approved", "rejected"},
}

func (s *Server) masterApplicationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /master/applications", s.masterListApplications)
	mux.HandleFunc("POST /master/applications/validate", s.masterValidateApplication)
	mux.HandleFunc("GET /master/applications/{application_id}", s.masterGetApplication)
	mux.HandleFunc("POST /master/applications/{application_id}/review", s.masterReviewApplication)
	mux.HandleFunc("POST /master/applications/{application_id}/decide-item-request/{request_id}", s.decideItemRequest)
}

func (s *Server) masterListApplications(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	skip, limit := q.Int("skip", 0), q.Int("limit", 100)
	user := q.UUID("user_id")
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	where, args := `(a.reviewer_id = $1 OR a.reviewer_id IS NULL)`, []any{u.ID, skip, limit}
	if status := r.URL.Query().Get("status"); status != "" {
		if !slices.Contains(applicationStatuses, status) {
			s.answer(w, r, nil, badRequest("Неизвестный статус: "+status))
			return
		}
		args = append(args, status)
		where += ` AND a.status = $` + strconv.Itoa(len(args)) + `::applicationstatus`
	}
	if rule := r.URL.Query().Get("rule_id_str"); rule != "" {
		args = append(args, rule)
		where += ` AND a.rule_id_str = $` + strconv.Itoa(len(args))
	}
	if user != nil {
		args = append(args, *user)
		where += ` AND a.user_id = $` + strconv.Itoa(len(args))
	}
	ctx := r.Context()
	rows, err := s.DB.Query(ctx, `SELECT `+applicationListCols+` FROM character_application a WHERE `+where+`
		ORDER BY a.updated_at DESC OFFSET $2 LIMIT $3`, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (applicationListOut, error) { return scanApplicationList(r) })
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for i := range list {
		if list[i].Reviewer, err = s.author(ctx, list[i].ReviewerID); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		owner := list[i].userID
		if list[i].User, err = s.author(ctx, &owner); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		if list[i].User == nil {
			list[i].User = &authorOut{} // не бывает: user_id обязателен
		}
	}
	s.answer(w, r, orEmpty(list), nil)
}

// visibleApplication — заявка, которую видит мастер: своя на проверку или без проверяющего.
func (s *Server) visibleApplication(w http.ResponseWriter, r *http.Request) (User, applicationOut, error) {
	u, err := s.master(w, r)
	if err != nil {
		return u, applicationOut{}, err
	}
	id, err := PathID(r, "application_id")
	if err != nil {
		return u, applicationOut{}, err
	}
	a, err := s.visibleTo(r.Context(), id, u.ID)
	return u, a, err
}

func (s *Server) visibleTo(ctx context.Context, id, master uuid.UUID) (applicationOut, error) {
	a, err := s.application(ctx, id, nil)
	if err == nil && a.ReviewerID != nil && *a.ReviewerID != master {
		err = applicationNotFound
	}
	return a, err
}

func (s *Server) masterGetApplication(w http.ResponseWriter, r *http.Request) {
	_, a, err := s.visibleApplication(w, r)
	s.answer(w, r, a, err)
}

func (s *Server) masterReviewApplication(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "application_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("new_status")
	status := b.Enum("new_status", applicationStatuses, false)
	comment := b.Str("comment", true)
	var proposed any
	if raw, ok := b.fields["proposed_data"]; ok && !isNull(raw) {
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			b.bad("proposed_data", "dict_type", "Input should be a valid dictionary")
		} else {
			proposed = string(raw)
		}
	}
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	a, err := s.visibleTo(ctx, id, u.ID)
	if err == nil && !slices.Contains(reviewTransitions[a.Status], *status) {
		err = badRequest("Переход «ApplicationStatus." + a.Status + "» → «ApplicationStatus." + *status + "» недопустим")
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx, `INSERT INTO application_review (id, application_id, author_id, status_set_to, comment,
				proposed_data, is_player_note, created_at) VALUES ($1, $2, $3, $4::applicationstatus, $5, $6::json, false, now())`,
			uuid.New(), a.ID, u.ID, *status, comment, proposed); err != nil {
			return struct{}{}, err
		}
		_, err := tx.Exec(ctx, `UPDATE character_application SET status = $2::applicationstatus, updated_at = now() WHERE id = $1`,
			a.ID, *status)
		return struct{}{}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.visibleTo(ctx, a.ID, u.ID)
	s.answer(w, r, out, err)
}

func (s *Server) masterValidateApplication(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.validateApplication(w, r)
}

func (s *Server) decideItemRequest(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	app, err := PathID(r, "application_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	req, err := PathID(r, "request_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("status")
	status := b.Enum("status", []string{"pending", "approved", "rejected", "modified"}, false)
	comment := b.Str("master_comment", true)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.visibleTo(ctx, app, u.ID); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	tag, err := s.DB.Exec(ctx, `UPDATE application_item_request SET status = $3::itemrequeststatus, master_comment = $4,
		decided_at = now(), decided_by_id = $5 WHERE id = $1 AND application_id = $2`, req, app, *status, comment, u.ID)
	if err == nil && tag.RowsAffected() == 0 {
		err = itemRequestNotFound
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list, err := s.itemRequests(ctx, `WHERE id = $1`, req)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, list[0], nil)
}

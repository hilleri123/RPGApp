package core

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Токены мастера — app/routes/api_tokens.py и app/services/api_tokens.py: выпустить, посмотреть,
// отозвать, прочитать журнал. Вход по самому токену (/api/v1) пока у Python.

var (
	tokenScopes   = []string{"read", "write", "comments", "launched"}
	tokenNotFound = failure{status: http.StatusNotFound, detail: "Токен не найден"}
)

func (s *Server) apiTokenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api-tokens", s.listAPITokens)
	mux.HandleFunc("POST /api-tokens", s.createAPIToken)
	mux.HandleFunc("DELETE /api-tokens/{token_id}", s.revokeAPIToken)
	mux.HandleFunc("GET /api-tokens/{token_id}/changes", s.apiTokenChanges)
}

// isoTime — datetime.isoformat(): FastAPI так пишет время в ответе без схемы.
type isoTime time.Time

func (t isoTime) MarshalJSON() ([]byte, error) {
	u := time.Time(t).UTC()
	out := u.Format("2006-01-02T15:04:05")
	if us := u.Nanosecond() / 1000; us != 0 {
		out += fmt.Sprintf(".%06d", us)
	}
	return []byte(`"` + out + `+00:00"`), nil
}

func isoOrNil(t *time.Time) *isoTime {
	if t == nil {
		return nil
	}
	v := isoTime(*t)
	return &v
}

type apiTokenOut struct {
	ID          uuid.UUID       `json:"id"`
	Name        string          `json:"name"`
	Hint        string          `json:"hint"`
	Scopes      json.RawMessage `json:"scopes"`
	ScenarioIDs json.RawMessage `json:"scenario_ids"`
	CreatedAt   isoTime         `json:"created_at"`
	ExpiresAt   *isoTime        `json:"expires_at"`
	LastUsedAt  *isoTime        `json:"last_used_at"`
	Token       *string         `json:"token,omitempty"`
}

const apiTokenCols = `id, name, hint, coalesce(scopes::text, 'null'), coalesce(scenario_ids::text, 'null'),
	created_at, expires_at, last_used_at`

func scanAPIToken(row pgx.Row) (apiTokenOut, error) {
	var o apiTokenOut
	var scopes, ids string
	var created time.Time
	var expires, used *time.Time
	err := row.Scan(&o.ID, &o.Name, &o.Hint, &scopes, &ids, &created, &expires, &used)
	o.Scopes, o.ScenarioIDs = json.RawMessage(scopes), json.RawMessage(ids)
	o.CreatedAt, o.ExpiresAt, o.LastUsedAt = isoTime(created), isoOrNil(expires), isoOrNil(used)
	return o, err
}

func (s *Server) listAPITokens(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT `+apiTokenCols+` FROM api_token
		WHERE user_id = $1 AND revoked_at IS NULL ORDER BY created_at DESC`, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (apiTokenOut, error) { return scanAPIToken(r) })
	s.answer(w, r, orEmpty(out), err)
}

// tokenBody — TokenIn: name 1..80 символов, scopes — непустой список из tokenScopes,
// scenario_ids — список uuid или null, days — 1..3650 или null, по умолчанию 90.
type tokenBody struct {
	name        string
	scopes      []string
	scenarioIDs []uuid.UUID // nil — все сценарии
	allIDs      bool
	days        *int
}

func readTokenBody(b *Body) (tokenBody, error) {
	var t tokenBody
	b.Required("name")
	if name := b.Str("name", false); name != nil {
		switch n := utf8.RuneCountInString(*name); {
		case n < 1:
			b.bad("name", "string_too_short", "String should have at least 1 character")
		case n > 80:
			b.bad("name", "string_too_long", "String should have at most 80 characters")
		}
		t.name = *name
	}
	b.Required("scopes")
	if raw, ok := b.fields["scopes"]; ok {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil || items == nil {
			b.bad("scopes", "list_type", "Input should be a valid list")
		} else if len(items) == 0 {
			b.bad("scopes", "too_short", "List should have at least 1 item after validation, not 0")
		}
		for i, item := range items {
			var s string
			if json.Unmarshal(item, &s) != nil || !slices.Contains(tokenScopes, s) {
				b.problems = append(b.problems, problem{Type: "literal_error", Loc: []any{"body", "scopes", i},
					Msg: "Input should be 'read', 'write', 'comments' or 'launched'"})
				continue
			}
			t.scopes = append(t.scopes, s)
		}
	}
	t.allIDs = true
	if raw, ok := b.fields["scenario_ids"]; ok && !isNull(raw) {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil || items == nil {
			b.bad("scenario_ids", "list_type", "Input should be a valid list")
		}
		t.allIDs = false
		t.scenarioIDs = []uuid.UUID{}
		for i, item := range items {
			var s string
			if json.Unmarshal(item, &s) != nil {
				b.problems = append(b.problems, problem{Type: "uuid_type", Loc: []any{"body", "scenario_ids", i},
					Msg: "UUID input should be a string, bytes or UUID object"})
				continue
			}
			id, err := uuid.Parse(s)
			if err != nil {
				b.problems = append(b.problems, problem{Type: "uuid_parsing", Loc: []any{"body", "scenario_ids", i},
					Msg: "Input should be a valid UUID"})
				continue
			}
			t.scenarioIDs = append(t.scenarioIDs, id)
		}
	}
	days := 90
	t.days = &days
	if b.Has("days") {
		t.days = b.IntOrNil("days")
		if t.days != nil && *t.days < 1 {
			b.bad("days", "greater_than_equal", "Input should be greater than or equal to 1")
		} else if t.days != nil && *t.days > 3650 {
			b.bad("days", "less_than_equal", "Input should be less than or equal to 3650")
		}
	}
	return t, b.Err()
}

func (s *Server) createAPIToken(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	t, err := readTokenBody(b)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if pyStrip(t.name) == "" {
		s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, detail: "Нужно название"})
		return
	}
	for _, id := range t.scenarioIDs {
		sc, err := s.scenario(ctx, s.DB, id)
		if err == nil {
			_, err = s.RequireScenario(ctx, u, sc, PermRead, true)
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	token := "rpg_" + base64.RawURLEncoding.EncodeToString(secret)
	sum := sha256.Sum256([]byte(token))
	scopes := []string{}
	for _, scope := range tokenScopes {
		if slices.Contains(t.scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	var ids any // NULL — все сценарии
	if !t.allIDs {
		list := make([]string, len(t.scenarioIDs))
		for i, id := range t.scenarioIDs {
			list[i] = id.String()
		}
		ids = jsonText(list)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	var expires *time.Time
	if t.days != nil && *t.days != 0 {
		e := now.AddDate(0, 0, *t.days)
		expires = &e
	}
	out, err := scanAPIToken(s.DB.QueryRow(ctx, `INSERT INTO api_token (id, user_id, name, token_hash, hint, scopes, scenario_ids, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6::json, $7::json, $8, $9) RETURNING `+apiTokenCols,
		uuid.New(), u.ID, pyStrip(t.name), hex.EncodeToString(sum[:]), token[:10], jsonText(scopes), ids, now, expires))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out.Token = &token
	write(w, http.StatusCreated, out)
}

func (s *Server) ownAPIToken(w http.ResponseWriter, r *http.Request) (uuid.UUID, *time.Time, error) {
	u, err := s.master(w, r)
	if err != nil {
		return uuid.Nil, nil, err
	}
	id, err := PathID(r, "token_id")
	if err != nil {
		return uuid.Nil, nil, err
	}
	var owner uuid.UUID
	var revoked *time.Time
	err = s.DB.QueryRow(r.Context(), `SELECT user_id, revoked_at FROM api_token WHERE id = $1`, id).Scan(&owner, &revoked)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != u.ID) {
		err = tokenNotFound
	}
	return id, revoked, err
}

func (s *Server) revokeAPIToken(w http.ResponseWriter, r *http.Request) {
	id, revoked, err := s.ownAPIToken(w, r)
	if err == nil && revoked == nil {
		_, err = s.DB.Exec(r.Context(), `UPDATE api_token SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type apiChangeOut struct {
	ID         uuid.UUID       `json:"id"`
	ScenarioID uuid.UUID       `json:"scenario_id"`
	Kind       string          `json:"kind"`
	EntityID   uuid.UUID       `json:"entity_id"`
	Name       *string         `json:"name"`
	Action     string          `json:"action"`
	Before     json.RawMessage `json:"before"`
	After      json.RawMessage `json:"after"`
	CreatedAt  isoTime         `json:"created_at"`
}

func (s *Server) apiTokenChanges(w http.ResponseWriter, r *http.Request) {
	id, _, err := s.ownAPIToken(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT id, scenario_id, entity_kind, entity_id, entity_name, action,
			coalesce(before::text, 'null'), coalesce(after::text, 'null'), created_at
		FROM api_change WHERE token_id = $1 ORDER BY created_at DESC LIMIT 100`, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (apiChangeOut, error) {
		var c apiChangeOut
		var before, after string
		var at time.Time
		err := r.Scan(&c.ID, &c.ScenarioID, &c.Kind, &c.EntityID, &c.Name, &c.Action, &before, &after, &at)
		c.Before, c.After, c.CreatedAt = json.RawMessage(before), json.RawMessage(after), isoTime(at)
		return c, err
	})
	s.answer(w, r, orEmpty(out), err)
}

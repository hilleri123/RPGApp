package core

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// API мастера по токену — /v1 (app/api_v1/app.py, services/api_tokens.py). Вход только по
// токену, куки здесь не действуют. Помощник мастера читает и заполняет сценарий и разбирает
// комментарии. Порядок проверок как у FastAPI: сначала токен, потом разбор запроса, потом права.

const (
	apiTokenPrefix = "rpg_"
	apiSeenStep    = time.Minute // last_used_at чаще не пишем
)

var (
	tokenDenied    = failure{status: http.StatusUnauthorized, detail: "Токен не подходит"}
	launchedClosed = failure{status: http.StatusForbidden, detail: "Запущенные игры этому токену не открыты: только заготовка"}
	gameIsClosed   = failure{status: http.StatusForbidden, detail: "Эта игра закрыта, менять её нельзя"}
)

// Свой OpenAPI и страница с ним: их собирает FastAPI, Go отдаёт сохранённые (masterapi_test.go
// сверяет их с Python). Адрес сервера в OpenAPI — BASE_URL этого стенда.
var (
	//go:embed masterapi_openapi.json
	masterOpenAPI []byte
	//go:embed masterapi_docs.html
	masterDocs []byte
)

// apiCaller — кто пришёл по токену. Токен не даёт больше прав, чем есть у самого мастера.
type apiCaller struct {
	user        User
	tokenID     uuid.UUID
	name        string
	scopes      []string
	scopesRaw   json.RawMessage
	allowed     []string // nil — все сценарии
	allowedRaw  json.RawMessage
	expiresAt   *time.Time
	hasAllowed  bool
	scopesValid bool
}

func (c *apiCaller) need(scope string) error {
	if !slices.Contains(c.scopes, scope) {
		return failure{status: http.StatusForbidden, detail: "У токена нет права «" + scope + "»"}
	}
	return nil
}

// maySee — токен на заготовку открывает и её запущенные копии.
func (c *apiCaller) maySee(id uuid.UUID, source *uuid.UUID) bool {
	if !c.hasAllowed {
		return true
	}
	src := "None"
	if source != nil {
		src = source.String()
	}
	return slices.Contains(c.allowed, id.String()) || slices.Contains(c.allowed, src)
}

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// apiWho — resolve у Python. Отказ ставит заголовок WWW-Authenticate.
func (s *Server) apiWho(w http.ResponseWriter, r *http.Request) (*apiCaller, error) {
	denied := func() (*apiCaller, error) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		return nil, tokenDenied
	}
	kind, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = pyStrip(token)
	if strings.ToLower(kind) != "bearer" || !strings.HasPrefix(token, apiTokenPrefix) {
		return denied()
	}
	ctx := r.Context()
	c := &apiCaller{}
	var userID uuid.UUID
	var scopes, allowed *string
	var expires, used, revoked *time.Time
	err := s.DB.QueryRow(ctx, `SELECT id, user_id, name, scopes::text, scenario_ids::text, expires_at, last_used_at,
			revoked_at FROM api_token WHERE token_hash = $1 LIMIT 1`, tokenDigest(token)).
		Scan(&c.tokenID, &userID, &c.name, &scopes, &allowed, &expires, &used, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return denied()
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if revoked != nil || (expires != nil && !expires.After(now)) {
		return denied()
	}
	u, err := s.userByID(ctx, s.DB, userID)
	var f failure
	if errors.As(err, &f) {
		return denied()
	}
	if err != nil {
		return nil, err
	}
	if !u.CanBeMaster && !u.IsAdmin {
		return denied()
	}
	if used == nil || now.Sub(*used) > apiSeenStep {
		if _, err := s.DB.Exec(ctx, `UPDATE api_token SET last_used_at = $2 WHERE id = $1`, c.tokenID, now); err != nil {
			return nil, err
		}
	}
	c.user, c.expiresAt = u, expires
	c.scopesRaw = textOrNull(scopes)
	c.allowedRaw = textOrNull(allowed)
	c.scopes = jsonStrings(c.scopesRaw)
	var list []any
	if allowed != nil && json.Unmarshal([]byte(*allowed), &list) == nil && list != nil {
		c.hasAllowed = true
		c.allowed = jsonStrings(c.allowedRaw)
	}
	return c, nil
}

func textOrNull(s *string) json.RawMessage {
	if s == nil {
		return json.RawMessage("null")
	}
	return json.RawMessage(*s)
}

// jsonStrings — строки из JSON-списка; прочее пропускается.
func jsonStrings(raw json.RawMessage) []string {
	var items []any
	_ = json.Unmarshal(raw, &items)
	var out []string
	for _, it := range items {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// apiScenario — Caller.scenario: виден ли токену, открыта ли запущенная игра, и право мастера.
func (s *Server) apiScenario(ctx context.Context, c *apiCaller, id uuid.UUID, write bool) (Scenario, error) {
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		return sc, err
	}
	if !c.maySee(sc.ID, sc.SourceScenarioID) {
		return sc, scenarioNotFound
	}
	if sc.IsSnapshot {
		if !slices.Contains(c.scopes, "launched") {
			return sc, launchedClosed
		}
		if write {
			var status *string
			if err := s.DB.QueryRow(ctx, `SELECT lifecycle_status FROM scenario WHERE id = $1`, id).Scan(&status); err != nil {
				return sc, err
			}
			if status != nil && *status == "closed" {
				return sc, gameIsClosed
			}
		}
	}
	need := PermRead
	if write {
		need = PermEditPartial
	}
	// Место игрока за чужим столом прав не даёт: API показывает тайны мастера.
	_, err = s.RequireScenario(ctx, c.user, sc, need, false)
	return sc, err
}

// apiInput — ошибки разбора пути, строки запроса и тела, разом, как у FastAPI.
type apiInput struct {
	r        *http.Request
	problems []problem
}

func (in *apiInput) id(name string) uuid.UUID {
	id, err := uuid.Parse(in.r.PathValue(name))
	if err != nil {
		in.problems = append(in.problems, problem{Type: "uuid_parsing", Loc: []any{"path", name}, Msg: "Input should be a valid UUID"})
	}
	return id
}

func (in *apiInput) literal(name string, options []string) string {
	v := in.r.PathValue(name)
	if !slices.Contains(options, v) {
		in.problems = append(in.problems, problem{Type: "literal_error", Loc: []any{"path", name}, Msg: literalMsg(options)})
	}
	return v
}

func literalMsg(options []string) string {
	quoted := make([]string, len(options))
	for i, o := range options {
		quoted[i] = "'" + o + "'"
	}
	return "Input should be " + strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
}

// body — тело-модель; ошибки тела идут после ошибок пути.
func (in *apiInput) body(b *Body, err error) {
	var f failure
	switch {
	case err != nil && errors.As(err, &f) && f.problems != nil:
		in.problems = append(in.problems, f.problems...)
	case b != nil:
		in.problems = append(in.problems, b.top().problems...)
	}
}

func (in *apiInput) err() error {
	if len(in.problems) == 0 {
		return nil
	}
	return failure{status: http.StatusUnprocessableEntity, problems: in.problems}
}

func (s *Server) masterAPIRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/docs", s.apiDocs)
	mux.HandleFunc("GET /v1/openapi.json", s.apiOpenAPI)
	mux.HandleFunc("GET /v1/me", s.apiMe)
	mux.HandleFunc("GET /v1/scenarios", s.apiScenarios)
	mux.HandleFunc("GET /v1/scenarios/{scenario_id}", s.apiScenarioAbout)
	mux.HandleFunc("GET /v1/scenarios/{scenario_id}/schema/{kind}", s.apiSchema)
	mux.HandleFunc("GET /v1/scenarios/{scenario_id}/comments", s.apiComments)
	mux.HandleFunc("GET /v1/scenarios/{scenario_id}/comments/{comment_id}/screenshot", s.apiCommentScreenshot)
	mux.HandleFunc("POST /v1/scenarios/{scenario_id}/comments/{comment_id}/answer", s.apiCommentAnswer)
	mux.HandleFunc("POST /v1/scenarios/{scenario_id}/comments/{comment_id}/done", s.apiCommentDone)
	mux.HandleFunc("GET /v1/scenarios/{scenario_id}/{kind}", s.apiList)
	mux.HandleFunc("GET /v1/scenarios/{scenario_id}/{kind}/{object_id}", s.apiGet)
	mux.HandleFunc("POST /v1/scenarios/{scenario_id}/{kind}", s.apiCreate)
	mux.HandleFunc("PATCH /v1/scenarios/{scenario_id}/{kind}/{object_id}", s.apiPatch)
	mux.HandleFunc("PUT /v1/scenarios/{scenario_id}/{kind}/{object_id}/images/{slot}", s.apiImage)
}

func (s *Server) apiDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(masterDocs)
}

func (s *Server) apiOpenAPI(w http.ResponseWriter, r *http.Request) {
	text := string(masterOpenAPI)
	doc := parseOrdered(&text)
	servers, _ := json.Marshal([]map[string]string{{"url": s.Media.BaseURL + "/v1"}})
	write(w, http.StatusOK, doc.with("servers", servers))
}

func (s *Server) apiMe(w http.ResponseWriter, r *http.Request) {
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, map[string]any{
		"master": c.user.FullName, "token": c.name, "scopes": c.scopesRaw,
		"scenario_ids": c.allowedRaw, "expires_at": pyTimeOrNil(c.expiresAt),
	}, nil)
}

type apiScenarioOut struct {
	ID       uuid.UUID  `json:"id"`
	Name     string     `json:"name"`
	Intro    *string    `json:"intro"`
	Rules    *string    `json:"rules"`
	Launched bool       `json:"launched"`
	DraftID  *uuid.UUID `json:"draft_id"`
}

const apiScenarioCols = `id, name, intro, rule_id_str, is_session_snapshot, source_scenario_id, user_id`

func scanAPIScenario(row pgx.Row) (apiScenarioOut, Scenario, error) {
	var o apiScenarioOut
	var sc Scenario
	err := row.Scan(&o.ID, &o.Name, &o.Intro, &o.Rules, &o.Launched, &o.DraftID, &sc.UserID)
	sc.ID, sc.IsSnapshot, sc.SourceScenarioID, sc.RuleID = o.ID, o.Launched, o.DraftID, o.Rules
	return o, sc, err
}

func (s *Server) apiScenarios(w http.ResponseWriter, r *http.Request) {
	c, err := s.apiWho(w, r)
	if err == nil {
		err = c.need("read")
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	shown := `is_session_snapshot IS false`
	if slices.Contains(c.scopes, "launched") {
		shown = `(is_session_snapshot IS false OR lifecycle_status IS DISTINCT FROM 'closed')`
	}
	rows, err := s.DB.Query(ctx, `SELECT `+apiScenarioCols+` FROM scenario WHERE `+shown+` AND test_owner_id IS NULL
		ORDER BY name, is_session_snapshot`)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	type found struct {
		out apiScenarioOut
		sc  Scenario
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (found, error) {
		o, sc, err := scanAPIScenario(row)
		return found{o, sc}, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out := []apiScenarioOut{}
	for _, f := range list {
		if !c.maySee(f.sc.ID, f.sc.SourceScenarioID) {
			continue
		}
		perm, err := s.permission(ctx, s.DB, c.user, f.sc)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		if atLeast(perm, PermRead) {
			out = append(out, f.out)
		}
	}
	s.answer(w, r, out, nil)
}

func (s *Server) apiScenarioAbout(w http.ResponseWriter, r *http.Request) {
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	id := in.id("scenario_id")
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("read"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.apiScenario(ctx, c, id, false); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	o, _, err := scanAPIScenario(s.DB.QueryRow(ctx, `SELECT `+apiScenarioCols+` FROM scenario WHERE id = $1`, id))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	counts := ordered{}
	for _, k := range apiKinds {
		var n int
		if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM `+k.table+` WHERE `+k.scope("$1"), id).Scan(&n); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		counts = counts.with(k.name, json.RawMessage(jsonText(n)))
	}
	rows, err := s.DB.Query(ctx, `SELECT key, label, description FROM scenario_tag WHERE scenario_id = $1 ORDER BY key`, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	type tagOut struct {
		Key         string  `json:"key"`
		Label       *string `json:"label"`
		Description *string `json:"description"`
	}
	tags, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (tagOut, error) {
		var t tagOut
		return t, row.Scan(&t.Key, &t.Label, &t.Description)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, map[string]any{
		"id": o.ID, "name": o.Name, "intro": o.Intro, "rules": o.Rules, "launched": o.Launched, "draft_id": o.DraftID,
		"counts": counts, "tags": orEmpty(tags),
	}, nil)
}

func (s *Server) apiSchema(w http.ResponseWriter, r *http.Request) {
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	id := in.id("scenario_id")
	k := apiKindOf(in.literal("kind", apiKindNames))
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("read"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.apiScenario(ctx, c, id, false)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	images := slices.Clone(k.images)
	if images == nil {
		images = []string{}
	}
	out := map[string]any{"kind": k.name, "rules": sc.RuleID, "fields": k.writable(), "images": images,
		"data": nil, "data_example": nil}
	if k.rule != "" {
		rule, err := checkedRule(sc.RuleID)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		shape, err := s.ruleCard(ctx, rule, "schema", k.rule, nil)
		if err == nil {
			shape, err = s.withNamePacks(ctx, shape, sc.ID)
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		out["data"] = shape
		rows, err := s.DB.Query(ctx, `SELECT data::text FROM `+k.table+` WHERE `+k.scope("$1")+` AND data IS NOT NULL LIMIT 20`, sc.ID)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		filled, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		// Самый заполненный объект нагляднее описания: длина str(data) у Python.
		best, size := json.RawMessage(nil), -1
		for _, text := range filled {
			raw := json.RawMessage(text)
			if !rawTruthy(raw) {
				raw = json.RawMessage("{}")
			}
			var v any
			_ = decodeNumbers(raw, &v)
			if n := len([]rune(pyReprJSON(v))); n > size {
				best, size = raw, n
			}
		}
		if best != nil {
			out["data_example"] = best
		}
	}
	s.answer(w, r, out, nil)
}

// apiJournal — строка api_change: что сделано по токену.
func apiJournal(ctx context.Context, tx pgx.Tx, c *apiCaller, scenario uuid.UUID, kind string, id uuid.UUID,
	name *string, action string, before, after any) error {
	_, err := tx.Exec(ctx, `INSERT INTO api_change (id, token_id, user_id, scenario_id, entity_kind, entity_id,
			entity_name, action, before, after, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now())`,
		uuid.New(), c.tokenID, c.user.ID, scenario, kind, id, name, action, apiJSON(before), apiJSON(after))
	return err
}

func apiJSON(v any) any {
	if v == nil {
		return nil
	}
	return jsonText(v)
}

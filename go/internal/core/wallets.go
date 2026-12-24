package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Кошельки персонажей и валюты сценария — app/routes/wallets.py и app/services/wallet_service.py.
// Суммы целые, в минус кошелёк не уходит, обмен — только нацело. Каждое движение пишется в журнал кошелька.

func (s *Server) walletRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/currencies", s.listCurrencies)
	mux.HandleFunc("PUT /scenarios/{scenario_id}/currencies", s.setCurrencies)
	mux.HandleFunc("GET /scenarios/{scenario_id}/characters/{character_id}/wallet", s.getWallet)
	mux.HandleFunc("POST /scenarios/{scenario_id}/characters/{character_id}/wallet/adjust", s.walletOp("adjust"))
	mux.HandleFunc("POST /scenarios/{scenario_id}/characters/{character_id}/wallet/transfer", s.walletOp("transfer"))
	mux.HandleFunc("POST /scenarios/{scenario_id}/characters/{character_id}/wallet/convert", s.walletOp("convert"))
}

// ── упорядоченный JSON-объект: Python хранит ключи в порядке вставки, и клиент их так и показывает ──

type kv struct {
	key string
	val json.RawMessage
}

type ordered []kv

func parseOrdered(raw *string) ordered {
	if raw == nil {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(*raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var out ordered
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return out
		}
		key, _ := t.(string)
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return out
		}
		out = out.with(key, v)
	}
	return out
}

func (o ordered) get(key string) json.RawMessage {
	for _, p := range o {
		if p.key == key {
			return p.val
		}
	}
	return nil
}

// with — как d[key] = v у dict: существующий ключ остаётся на месте.
func (o ordered) with(key string, v json.RawMessage) ordered {
	for i, p := range o {
		if p.key == key {
			out := append(ordered{}, o...)
			out[i].val = v
			return out
		}
	}
	return append(append(ordered{}, o...), kv{key, v})
}

func (o ordered) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, p := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := json.Marshal(p.key)
		buf.Write(k)
		buf.WriteByte(':')
		var c bytes.Buffer
		if err := json.Compact(&c, p.val); err != nil {
			return nil, err
		}
		buf.Write(c.Bytes())
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// jsonInt — int(v or 0) для числа из JSON.
func jsonInt(raw json.RawMessage) int {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return int(math.Trunc(x))
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

type balance struct {
	currency string
	amount   int
}

type balanceList []balance

func (b balanceList) get(currency string) int {
	for _, x := range b {
		if x.currency == currency {
			return x.amount
		}
	}
	return 0
}

func (b balanceList) set(currency string, amount int) balanceList {
	for i, x := range b {
		if x.currency == currency {
			out := append(balanceList{}, b...)
			out[i].amount = amount
			return out
		}
	}
	return append(append(balanceList{}, b...), balance{currency, amount})
}

func (b balanceList) MarshalJSON() ([]byte, error) {
	o := ordered{}
	for _, x := range b {
		o = append(o, kv{x.currency, json.RawMessage(strconv.Itoa(x.amount))})
	}
	return o.MarshalJSON()
}

func balancesOf(data ordered) balanceList {
	out := balanceList{}
	raw := string(data.get("balances"))
	for _, p := range parseOrdered(&raw) {
		out = append(out, balance{p.key, jsonInt(p.val)})
	}
	return out
}

// ── валюты ──

type currency struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Rate  int    `json:"rate"`
}

var defaultCurrencies = []map[string]any{{"id": "coin", "title": "Монеты", "rate": float64(1)}}

// anyStr — str(v) для значения из JSON.
func anyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return pyFormat(v)
}

func anyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case float64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case bool:
		return x
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// mergeCurrencies — валюты правил, перекрытые и дополненные валютами сценария (по id).
func mergeCurrencies(ruleRows []map[string]any, scenarioRows []any) []currency {
	var out []currency
	at := map[string]int{}
	put := func(c currency) {
		if i, ok := at[c.ID]; ok {
			out[i] = c
			return
		}
		at[c.ID] = len(out)
		out = append(out, c)
	}
	for _, row := range ruleRows {
		if !anyTruthy(row["id"]) {
			continue
		}
		id := anyStr(row["id"])
		title := id
		if anyTruthy(row["title"]) {
			title = anyStr(row["title"])
		}
		rate := 1
		if anyTruthy(row["rate"]) {
			rate = pyIntOf(row["rate"])
		}
		put(currency{id, title, rate})
	}
	for _, item := range scenarioRows {
		row, ok := item.(map[string]any)
		if !ok || !anyTruthy(row["id"]) {
			continue
		}
		id := anyStr(row["id"])
		base := currency{id, id, 1}
		if i, ok := at[id]; ok {
			base = out[i]
		}
		title := base.Title
		if anyTruthy(row["title"]) {
			title = anyStr(row["title"])
		}
		rate := base.Rate
		if anyTruthy(row["rate"]) {
			rate = pyIntOf(row["rate"])
		}
		put(currency{id, title, max(1, rate)})
	}
	if out == nil {
		out = []currency{}
	}
	return out
}

func pyIntOf(v any) int {
	raw, _ := json.Marshal(v)
	return jsonInt(raw)
}

// currencies — currencies_for_scenario: валюты правил (или монеты по умолчанию) с правками мастера.
func (s *Server) currencies(ctx context.Context, q querier, scenario uuid.UUID) ([]currency, error) {
	var rule, data *string
	err := q.QueryRow(ctx, `SELECT rule_id_str, data::text FROM scenario WHERE id = $1`, scenario).Scan(&rule, &data)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var scenarioRows []any
	if list, ok := jsonObject(data)["currencies"].([]any); ok {
		scenarioRows = list
	}
	var ruleRows []map[string]any
	if rule != nil {
		if schema, err := s.ruleCard(ctx, *rule, "schema", "wallet", nil); err == nil {
			if m, ok := schema.(map[string]any); ok {
				if list, ok := m["currencies"].([]any); ok {
					for _, x := range list {
						if row, ok := x.(map[string]any); ok {
							ruleRows = append(ruleRows, row)
						}
					}
				}
			}
		}
	}
	if len(ruleRows) == 0 {
		ruleRows = defaultCurrencies
	}
	return mergeCurrencies(ruleRows, scenarioRows), nil
}

func (s *Server) listCurrencies(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.currencies(r.Context(), s.DB, sc.ID)
	s.answer(w, r, out, err)
}

func (s *Server) setCurrencies(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var items []json.RawMessage
	root := &Body{fields: map[string]json.RawMessage{}}
	switch trimmed := bytes.TrimSpace(raw); {
	case len(trimmed) == 0 || isNull(trimmed):
		// Пустое тело и null FastAPI считает непришедшим.
		root.bad("", "missing", "Field required")
	case json.Unmarshal(raw, &items) != nil:
		root.bad("", "list_type", "Input should be a valid list")
	}
	var sent []currency
	for i, item := range items {
		sub := &Body{root: root, loc: []any{"body", i}}
		if json.Unmarshal(item, &sub.fields) != nil || sub.fields == nil {
			sub.fields = map[string]json.RawMessage{}
			sub.bad("", "model_attributes_type", "Input should be a valid dictionary or object to extract fields from")
			continue
		}
		sub.Required("id")
		id := sub.Str("id", false)
		title := sub.Str("title", false)
		rate := sub.Int("rate", 1)
		if id == nil {
			continue
		}
		c := currency{ID: *id, Rate: rate}
		if title != nil {
			c.Title = *title
		}
		sent = append(sent, c)
	}
	if err := root.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	stored := []currency{}
	for _, c := range sent {
		id := pyStrip(c.ID)
		if id == "" {
			continue
		}
		title := c.Title
		if title == "" {
			title = c.ID
		}
		stored = append(stored, currency{id, title, max(1, c.Rate)})
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) ([]currency, error) {
		var data *string
		if err := tx.QueryRow(ctx, `SELECT data::text FROM scenario WHERE id = $1`, e.Scenario.ID).Scan(&data); err != nil {
			return nil, err
		}
		list, _ := json.Marshal(stored)
		next, err := json.Marshal(parseOrdered(data).with("currencies", list))
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE scenario SET data = $2::text::json WHERE id = $1`, e.Scenario.ID, string(next)); err != nil {
			return nil, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return nil, err
		}
		return s.currencies(ctx, tx, e.Scenario.ID)
	})
	s.answer(w, r, out, err)
}

// ── кошелёк ──

type wallet struct {
	id, character uuid.UUID
	version       int
	data          ordered
}

type walletEntryOut struct {
	ID           string   `json:"id"`
	CurrencyID   string   `json:"currency_id"`
	Amount       int64    `json:"amount"`
	Kind         string   `json:"kind"`
	Reason       string   `json:"reason"`
	Counterparty *string  `json:"counterparty"`
	OperationID  string   `json:"operation_id"`
	CreatedAt    *isoTime `json:"created_at"`
}

type walletOut struct {
	ID          string           `json:"id"`
	CharacterID string           `json:"character_id"`
	Version     int              `json:"version"`
	Data        ordered          `json:"data"`
	Balances    balanceList      `json:"balances"`
	Currencies  []currency       `json:"currencies"`
	Entries     []walletEntryOut `json:"entries"`
}

// ensureWallet — кошелёк персонажа; заводится при первом обращении.
func ensureWallet(ctx context.Context, q pgx.Tx, character uuid.UUID) (wallet, error) {
	var wt wallet
	var data *string
	err := q.QueryRow(ctx, `SELECT id, character_id, version, data::text FROM wallet WHERE character_id = $1 ORDER BY ctid LIMIT 1`,
		character).Scan(&wt.id, &wt.character, &wt.version, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		wt = wallet{id: uuid.New(), character: character, version: 1,
			data: ordered{{"balances", json.RawMessage("{}")}}}
		_, err = q.Exec(ctx, `INSERT INTO wallet (id, character_id, data, version, changed_at)
			VALUES ($1, $2, '{"balances": {}}', 1, now())`, wt.id, character)
		return wt, err
	}
	wt.data = parseOrdered(data)
	return wt, err
}

// storeWallet — новые остатки (нулевые не хранятся), версия кошелька и, пока идёт игра, строка журнала стола.
func storeWallet(ctx context.Context, tx pgx.Tx, wt *wallet, balances balanceList) error {
	kept := balanceList{}
	for _, b := range balances {
		if b.amount != 0 {
			kept = append(kept, b)
		}
	}
	raw, _ := json.Marshal(kept)
	wt.data = wt.data.with("balances", raw)
	wt.version++
	text, err := json.Marshal(wt.data)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE wallet SET data = $2::text::json, version = $3, changed_at = now() WHERE id = $1`,
		wt.id, string(text), wt.version); err != nil {
		return err
	}
	// Объекты сессии доставляются по журналу: версия видна, только пока сессия идёт.
	_, err = tx.Exec(ctx, `INSERT INTO object_change (object_type, object_id, version, op, changed_at)
		SELECT 'wallet', $1, $2, 'updated', now() WHERE EXISTS (
			SELECT 1 FROM game_session g JOIN character_scenario cs
				ON cs.scenario_id = g.launched_scenario_id OR cs.scenario_id = g.scenario_id
			WHERE cs.character_id = $3 AND g.is_active)`, wt.id, wt.version, wt.character)
	return err
}

func walletEntry(ctx context.Context, tx pgx.Tx, wt wallet, currency string, amount int, kind, reason string, op uuid.UUID,
	user uuid.UUID, counterparty *uuid.UUID) error {
	// clock_timestamp: движения одной операции идут в журнале по порядку, как у Python с его now() на каждой строке.
	_, err := tx.Exec(ctx, `INSERT INTO wallet_entry (id, wallet_id, currency_id, amount, kind, reason, counterparty_wallet_id,
			operation_id, created_by_user_id, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, clock_timestamp())`,
		uuid.New(), wt.id, currency, amount, kind, reason, counterparty, op, user)
	return err
}

func (s *Server) walletBody(ctx context.Context, q pgx.Tx, scenario, character uuid.UUID) (walletOut, error) {
	wt, err := ensureWallet(ctx, q, character)
	if err != nil {
		return walletOut{}, err
	}
	currencies, err := s.currencies(ctx, q, scenario)
	if err != nil {
		return walletOut{}, err
	}
	rows, err := q.Query(ctx, `SELECT e.id, e.currency_id, e.amount, e.kind, e.reason, e.counterparty_wallet_id, pc.name,
			e.operation_id, e.created_at
		FROM wallet_entry e LEFT JOIN wallet o ON o.id = e.counterparty_wallet_id
		LEFT JOIN player_character pc ON pc.id = o.character_id
		WHERE e.wallet_id = $1 ORDER BY e.created_at DESC LIMIT 50`, wt.id)
	if err != nil {
		return walletOut{}, err
	}
	entries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (walletEntryOut, error) {
		var e walletEntryOut
		var id, op uuid.UUID
		var other *uuid.UUID
		var name, reason *string
		var at *time.Time
		err := r.Scan(&id, &e.CurrencyID, &e.Amount, &e.Kind, &reason, &other, &name, &op, &at)
		e.ID, e.OperationID, e.Reason, e.CreatedAt = id.String(), op.String(), orDefault(reason, ""), isoOrNil(at)
		if other != nil {
			e.Counterparty = name
		}
		return e, err
	})
	if err != nil {
		return walletOut{}, err
	}
	data := wt.data
	if data == nil {
		data = ordered{}
	}
	return walletOut{ID: wt.id.String(), CharacterID: wt.character.String(), Version: wt.version, Data: data,
		Balances: balancesOf(wt.data), Currencies: currencies, Entries: orEmpty(entries)}, nil
}

var notInScenarioCharacter = failure{status: http.StatusNotFound, detail: "Персонаж не в этом сценарии"}

func member(ctx context.Context, q querier, scenario, character uuid.UUID) error {
	var in bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM character_scenario WHERE scenario_id = $1 AND character_id = $2)`,
		scenario, character).Scan(&in)
	if err == nil && !in {
		err = notInScenarioCharacter
	}
	return err
}

func (s *Server) getWallet(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	character, charErr := PathID(r, "character_id")
	if err != nil {
		var f failure
		if errors.As(err, &f) && f.problems != nil {
			err = mergeProblems(err, charErr)
		}
		s.answer(w, r, nil, err)
		return
	}
	if charErr != nil {
		s.answer(w, r, nil, charErr)
		return
	}
	ctx := r.Context()
	if err := member(ctx, s.DB, sc.ID, character); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (walletOut, error) { return s.walletBody(ctx, tx, sc.ID, character) })
	s.answer(w, r, out, err)
}

func walletFailure(msg string) error { return failure{status: http.StatusBadRequest, detail: msg} }

func knownCurrency(list []currency, id string) (currency, error) {
	for _, c := range list {
		if c.ID == id {
			return c, nil
		}
	}
	return currency{}, walletFailure("Неизвестная валюта: " + id)
}

// walletOp — мастер начисляет или списывает, переводит другому персонажу сценария или меняет валюту.
func (s *Server) walletOp(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		e, err := s.ScenarioEdit(w, r, PermEditPartial)
		defer e.Release()
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		character, charErr := PathID(r, "character_id")
		b, err := ReadBody(r)
		if err != nil {
			s.answer(w, r, nil, mergeProblems(charErr, err))
			return
		}
		var cur, from, to, reason string
		var target *uuid.UUID
		str := func(name string) string {
			b.Required(name)
			if v := b.Str(name, false); v != nil {
				return *v
			}
			return ""
		}
		switch kind {
		case "adjust":
			cur = str("currency")
		case "transfer":
			b.Required("to_character_id")
			if b.Has("to_character_id") && b.Raw("to_character_id") == nil {
				b.bad("to_character_id", "uuid_type", "UUID input should be a string, bytes or UUID object")
			}
			target = b.UUID("to_character_id")
			cur = str("currency")
		case "convert":
			from, to = str("from_currency"), str("to_currency")
		}
		b.Required("amount")
		amount := b.Int("amount", 0)
		if kind != "convert" {
			if v := b.Str("reason", false); v != nil {
				reason = *v
			}
		}
		if err := mergeProblems(charErr, b.Err()); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		ctx := r.Context()
		if target != nil {
			if err := member(ctx, s.DB, e.Scenario.ID, *target); err != nil {
				s.answer(w, r, nil, err)
				return
			}
		}
		if err := member(ctx, s.DB, e.Scenario.ID, character); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		user := e.User.ID
		out, err := inTx(ctx, s, func(tx pgx.Tx) (walletOut, error) {
			currencies, err := s.currencies(ctx, tx, e.Scenario.ID)
			if err != nil {
				return walletOut{}, err
			}
			mv := walletMove{kind: kind, character: character, target: target, cur: cur, from: from, to: to,
				amount: amount, reason: reason, user: user}
			if err := applyWallet(ctx, tx, mv, currencies); err != nil {
				return walletOut{}, err
			}
			return s.walletBody(ctx, tx, e.Scenario.ID, character)
		})
		e.Release()
		if err == nil {
			s.notify(ctx, e.Scenario, []string{"characters"}, nil)
		}
		s.answer(w, r, out, err)
	}
}

// walletMove — одно движение денег: начислить, перевести или обменять.
type walletMove struct {
	kind          string
	character     uuid.UUID
	target        *uuid.UUID
	cur, from, to string
	amount        int
	reason        string
	user          uuid.UUID
}

// applyWallet проводит движение в открытой транзакции. Отказ по правилам — walletFailure.
func applyWallet(ctx context.Context, tx pgx.Tx, mv walletMove, currencies []currency) error {
	op := uuid.New()
	switch mv.kind {
	case "adjust":
		wt, err := ensureWallet(ctx, tx, mv.character)
		if err != nil {
			return err
		}
		if _, err := knownCurrency(currencies, mv.cur); err != nil {
			return err
		}
		if mv.amount == 0 {
			return walletFailure("Сумма не может быть нулевой")
		}
		have := balancesOf(wt.data)
		left := have.get(mv.cur) + mv.amount
		if left < 0 {
			return walletFailure(fmt.Sprintf("Не хватает: есть %d", have.get(mv.cur)))
		}
		if err := walletEntry(ctx, tx, wt, mv.cur, mv.amount, "adjust", mv.reason, op, mv.user, nil); err != nil {
			return err
		}
		if err := storeWallet(ctx, tx, &wt, have.set(mv.cur, left)); err != nil {
			return err
		}
	case "transfer":
		src, err := ensureWallet(ctx, tx, mv.character)
		if err != nil {
			return err
		}
		dst, err := ensureWallet(ctx, tx, *mv.target)
		if err != nil {
			return err
		}
		if _, err := knownCurrency(currencies, mv.cur); err != nil {
			return err
		}
		if mv.amount <= 0 {
			return walletFailure("Переводится положительная сумма")
		}
		if src.id == dst.id {
			return walletFailure("Перевод самому себе")
		}
		from, into := balancesOf(src.data), balancesOf(dst.data)
		if from.get(mv.cur) < mv.amount {
			return walletFailure(fmt.Sprintf("Не хватает: есть %d", from.get(mv.cur)))
		}
		from = from.set(mv.cur, from.get(mv.cur)-mv.amount)
		into = into.set(mv.cur, into.get(mv.cur)+mv.amount)
		if err := walletEntry(ctx, tx, src, mv.cur, -mv.amount, "transfer", mv.reason, op, mv.user, &dst.id); err != nil {
			return err
		}
		if err := walletEntry(ctx, tx, dst, mv.cur, mv.amount, "transfer", mv.reason, op, mv.user, &src.id); err != nil {
			return err
		}
		if err := storeWallet(ctx, tx, &src, from); err != nil {
			return err
		}
		if err := storeWallet(ctx, tx, &dst, into); err != nil {
			return err
		}
	case "convert":
		wt, err := ensureWallet(ctx, tx, mv.character)
		if err != nil {
			return err
		}
		src, err := knownCurrency(currencies, mv.from)
		if err != nil {
			return err
		}
		dst, err := knownCurrency(currencies, mv.to)
		if err != nil {
			return err
		}
		if mv.from == mv.to {
			return walletFailure("Обмен валюты на саму себя")
		}
		if mv.amount <= 0 {
			return walletFailure("Обменивается положительная сумма")
		}
		base := mv.amount * src.Rate
		if base%dst.Rate != 0 {
			return walletFailure(fmt.Sprintf("%d не обменивается нацело: курс %d:%d", mv.amount, src.Rate, dst.Rate))
		}
		got := base / dst.Rate
		have := balancesOf(wt.data)
		if have.get(mv.from) < mv.amount {
			return walletFailure(fmt.Sprintf("Не хватает: есть %d", have.get(mv.from)))
		}
		have = have.set(mv.from, have.get(mv.from)-mv.amount)
		have = have.set(mv.to, have.get(mv.to)+got)
		if err := walletEntry(ctx, tx, wt, mv.from, -mv.amount, "convert", "обмен", op, mv.user, nil); err != nil {
			return err
		}
		if err := walletEntry(ctx, tx, wt, mv.to, got, "convert", "обмен", op, mv.user, nil); err != nil {
			return err
		}
		if err := storeWallet(ctx, tx, &wt, have); err != nil {
			return err
		}
	}
	return nil
}

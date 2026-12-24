package core

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Заготовленные жесты в шаге хода (app/services/prepared_seeds.py): клиент прислал usePreparedSeed,
// и текущая стадия — бросок из реестра. Картинки забираются из запаса игрока до вопроса правилам
// и возвращаются в начало запаса, если шаг не прошёл.

// singleSeedFields — SINGLE_SEED_FIELDS: одна картинка в одно поле входа стадии.
var singleSeedFields = map[string]string{
	"perform_move.roll":          "roll_seed",
	"common.free_dice_roll.roll": "roll_seed",
	"gumshoe.attack.roll":        "canvas_seed",
	"gumshoe.attack.damage":      "damage_seed",
	"gumshoe.contest.roll":       "canvas_seed",
	"john.action.canvas":         "canvas_seed",
	"initiative.tie_canvas":      "canvas_seed",
	"prerollconfirm":             "canvas_seed",
}

func seedStage(stage string) bool {
	if _, ok := singleSeedFields[stage]; ok {
		return true
	}
	switch stage {
	case "perform_move.damage_roll", "perform_move.change_manifest", "gumshoe.terrify.roll", "initiative.roll":
		return true
	}
	return false
}

// pyStrOr — str(value or ""): строка, число и True — как у Python; список и словарь Go не берёт.
func pyStrOr(v any) (string, bool) {
	if !truthy(v) {
		return "", true
	}
	switch x := v.(type) {
	case string:
		return x, true
	case bool:
		return "True", true // False сюда не дойдёт: он ложен
	case json.Number:
		return pyNumStr(x)
	}
	return "", false // str() списка и словаря — repr, его Go не повторяет
}

// pyNumStr — str() числа, прочитанного json у Python: целое как есть, дробь — repr(float).
func pyNumStr(x json.Number) (string, bool) {
	if n, ok := new(big.Int).SetString(x.String(), 10); ok {
		return n.String(), true // -0 у Python — просто 0
	}
	f, err := strconv.ParseFloat(x.String(), 64)
	if err != nil || math.IsInf(f, 0) {
		return "", false
	}
	return pyFloatRepr(f), true
}

func dictOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func listLen(v any) int {
	if l, ok := v.([]any); ok {
		return len(l)
	}
	return 0
}

// resolveSeedStage — стадия, которой можно отдать жест. Клиентский _stageKey не перебивает сервер.
func resolveSeedStage(wf, data map[string]any) (string, bool) {
	phase, ok1 := pyStrOr(wf["stageKey"])
	wizard := dictOf(dictOf(wf["stageData"])["wizard"])
	current, ok2 := pyStrOr(wizard["currentKey"])
	requested, ok3 := pyStrOr(data["_stageKey"])
	if !ok1 || !ok2 || !ok3 {
		return "", false
	}
	if seedStage(phase) {
		return phase, true
	}
	if seedStage(current) && (requested == "" || requested == current) {
		return current, true
	}
	return "", true
}

// contextAlreadyRolled — бросок этой стадии уже сделан.
func contextAlreadyRolled(stage string, wf map[string]any) bool {
	ctx := dictOf(wf["context"])
	entry := dictOf(ctx["entry"])
	switch stage {
	case "perform_move.roll":
		return listLen(dictOf(entry["roll"])["dice"]) >= 2
	case "common.free_dice_roll.roll":
		return listLen(dictOf(ctx["roll"])["dice"]) > 0
	case "gumshoe.attack.roll":
		return listLen(entry["dice"]) > 0
	case "gumshoe.attack.damage":
		return listLen(entry["damage_rolls"]) > 0
	case "john.action.canvas":
		return listLen(entry["dice_results"]) > 0
	}
	return false
}

// keyOrder — ключи объекта по порядку JSON; повтор стоит на месте первого, как в dict у Python.
func keyOrder(t *otree) []string {
	var out []string
	seen := map[string]bool{}
	if !t.isObject() {
		return nil
	}
	for _, kv := range t.obj {
		if !seen[kv.key] {
			seen[kv.key] = true
			out = append(out, kv.key)
		}
	}
	return out
}

// consumePlan — сколько пустых слотов закрыть и как записать картинки. false — Go не берётся.
func consumePlan(stage string, data map[string]any, raw *otree) (int, func([]string) int, bool) {
	unused := func([]string) int { return 0 }
	one := func(field string) (int, func([]string) int, bool) {
		if truthy(data[field]) {
			return 0, unused, true
		}
		return 1, func(images []string) int {
			if len(images) == 0 {
				return 0
			}
			data[field] = images[0]
			return 1
		}, true
	}
	switch stage {
	case "initiative.roll":
		op, ok := pyStrOr(data["op"])
		if !ok {
			return 0, nil, false
		}
		if op != "roll" {
			return 0, unused, true
		}
		return one("roll_seed")
	case "perform_move.change_manifest":
		spec, isDict := data["commit_roll"].(map[string]any)
		// str(spec.get("roll_seed") or "") непусто ровно тогда, когда значение истинно.
		if !isDict || !truthy(spec["id"]) || truthy(spec["roll_seed"]) {
			return 0, unused, true
		}
		return 1, func(images []string) int {
			if len(images) == 0 {
				return 0
			}
			spec["roll_seed"] = images[0]
			return 1
		}, true
	case "perform_move.damage_roll", "gumshoe.terrify.roll":
		name := "rollsById"
		if stage == "gumshoe.terrify.roll" {
			name = "seeds"
		}
		holder, isDict := data[name].(map[string]any)
		if !isDict {
			return 0, unused, true
		}
		var keys []string
		for _, key := range keyOrder(raw.get(name)) {
			if stage == "gumshoe.terrify.roll" {
				if !truthy(holder[key]) {
					keys = append(keys, key)
				}
				continue
			}
			item, ok := holder[key].(map[string]any)
			if ok && truthy(item["committed"]) && !truthy(item["roll_seed"]) {
				keys = append(keys, key)
			}
		}
		return len(keys), func(images []string) int {
			used := 0
			for i, key := range keys {
				if i >= len(images) {
					break
				}
				if stage == "gumshoe.terrify.roll" {
					holder[key] = images[i]
				} else {
					holder[key].(map[string]any)["roll_seed"] = images[i]
				}
				used++
			}
			return used
		}, true
	}
	field, ok := singleSeedFields[stage]
	if !ok {
		return 0, unused, true
	}
	return one(field)
}

// takeSeeds — fill_prepared_seeds: забирает жесты и пишет их во вход стадии. Флаг снимается всегда.
// Ответ — забранные картинки; false — шаг ведёт Python, и запас не тронут.
func (s *Server) takeSeeds(ctx context.Context, w *liveWorld, user uuid.UUID, workflow []byte, rawInput []byte,
	input map[string]any) ([]string, bool, error) {
	flag, has := input["usePreparedSeed"]
	delete(input, "usePreparedSeed")
	if !has || !truthy(flag) {
		return nil, true, nil
	}
	var wf map[string]any
	if decodeNumbers(workflow, &wf) != nil {
		wf = map[string]any{}
	}
	stage, ok := resolveSeedStage(wf, input)
	if !ok {
		return nil, false, nil
	}
	if stage == "" || contextAlreadyRolled(stage, wf) {
		return nil, true, nil
	}
	raw, err := parseTree(rawInput)
	if err != nil {
		return nil, false, nil
	}
	needed, apply, ok := consumePlan(stage, input, raw)
	if !ok {
		return nil, false, nil
	}
	if needed <= 0 {
		return nil, true, nil
	}
	images, err := s.claimSeeds(ctx, w.session, user, needed)
	if err != nil || len(images) == 0 {
		return nil, true, err
	}
	used := apply(images)
	if used < len(images) {
		if err := s.restoreSeeds(ctx, w.session, user, images[used:]); err != nil {
			return images[:used], true, err
		}
	}
	return images[:used], true, nil
}

// claimSeeds — claim_for_user: первые картинки запаса, своей транзакцией.
func (s *Server) claimSeeds(ctx context.Context, session, user uuid.UUID, count int) ([]string, error) {
	return inTx(ctx, s, func(tx pgx.Tx) ([]string, error) {
		var player uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM player WHERE game_session_id = $1 AND user_id = $2 LIMIT 1`,
			session, user).Scan(&player)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		rows, err := tx.Query(ctx, `SELECT id, image FROM prepared_roll_seed WHERE player_id = $1
			ORDER BY position, created_at, id LIMIT $2 FOR UPDATE SKIP LOCKED`, player, count)
		if err != nil {
			return nil, err
		}
		type seed struct {
			id    uuid.UUID
			image string
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (seed, error) {
			var sd seed
			return sd, r.Scan(&sd.id, &sd.image)
		})
		if err != nil {
			return nil, err
		}
		images := make([]string, 0, len(list))
		for _, sd := range list {
			if _, err := tx.Exec(ctx, `DELETE FROM prepared_roll_seed WHERE id = $1`, sd.id); err != nil {
				return nil, err
			}
			images = append(images, sd.image)
		}
		return images, nil
	})
}

// restoreSeeds — restore_for_user: картинки снова в начале запаса, прежние — следом.
func (s *Server) restoreSeeds(ctx context.Context, session, user uuid.UUID, images []string) error {
	if len(images) == 0 {
		return nil
	}
	_, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		var player uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM player WHERE game_session_id = $1 AND user_id = $2 LIMIT 1`,
			session, user).Scan(&player)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		rows, err := tx.Query(ctx, `SELECT id FROM prepared_roll_seed WHERE player_id = $1 ORDER BY position`, player)
		if err != nil {
			return false, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return false, err
		}
		for i, id := range ids {
			if _, err := tx.Exec(ctx, `UPDATE prepared_roll_seed SET position = $2 WHERE id = $1`, id, len(images)+i); err != nil {
				return false, err
			}
		}
		for i, image := range images {
			if _, err := tx.Exec(ctx, `INSERT INTO prepared_roll_seed (id, player_id, position, image) VALUES ($1, $2, $3, $4)`,
				uuid.New(), player, i, image); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return err
}

// giveBackSeeds — _give_back_prepared_seeds: сбой возврата игру не держит.
func (s *Server) giveBackSeeds(ctx context.Context, w *liveWorld, user uuid.UUID, images []string) {
	if err := s.restoreSeeds(context.WithoutCancel(ctx), w.session, user, images); err != nil {
		s.Log.Error("возврат заготовленных жестов", "session", w.session, "err", err)
	}
}

// cloneInput — копия входа шага со всеми вложенными объектами и списками.
func cloneInput(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneInput(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneValue(item)
		}
		return out
	}
	return v
}

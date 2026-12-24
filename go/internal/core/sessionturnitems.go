package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Операции правил над предметами и деньгами (item_move, item_remove, item_add, money_add в
// app/rules/operations.py). Проверки идут в том же порядке, что у Python: отказ совпадает текстом.
// Всё, что Python разобрал бы с исключением (нет поля, не тот тип), Go отдаёт ему до любой записи.

// opTarget — куда кладётся предмет: персонаж, НПС или контейнер.
type opTarget struct {
	kind string
	id   uuid.UUID
	bad  error // неверный id: Python откажет после проверки самого предмета
}

// newItemOp — предмет, который правила заводят (item.add).
type newItemOp struct {
	name        string
	description *string
	data        *otree
	tags        []string
	qty         *int
	// noName — имени нет: Python сначала ищет адресата и только потом падает на given["name"].
	noName bool
}

// planID — _uuid(op["id"]): неверный id — отказ, а то, чего Python не прочтёт, — false.
func planID(node *otree) (uuid.UUID, error, bool) {
	if node == nil {
		return uuid.Nil, nil, false
	}
	if id, ok := opUUID(node); ok {
		return id, nil, true
	}
	if s, isStr := strictString(node.raw); isStr && node.kind == 0 {
		return uuid.Nil, refuseOp("Неверный id %s", s), true
	}
	if node.isNull() {
		return uuid.Nil, refuseOp("Неверный id None"), true
	}
	return uuid.Nil, nil, false
}

// planQty — количество предмета: Python берёт int(qty), так что годится и целое строкой ("2", " -3 ").
// Строку, которую int() разбирает сложнее (подчёркивания, не ASCII-цифры), дробь и bool Go не берёт.
// text — как количество выведет f-строка: у строки — она сама.
func planQty(node *otree) (*int, string, bool) {
	if node != nil && node.kind == 0 {
		if s, ok := strictString(node.raw); ok {
			digits := strings.TrimSpace(s)
			body := strings.TrimLeft(digits, "+-")
			if len(digits)-len(body) > 1 || body == "" || strings.Trim(body, "0123456789") != "" {
				return nil, "", false
			}
			n, err := strconv.Atoi(digits)
			if err != nil {
				return nil, "", false
			}
			return &n, s, true
		}
	}
	n, ok := planInt(node)
	if n == nil {
		return n, "", ok
	}
	return n, strconv.Itoa(*n), ok
}

// planInt — необязательное целое: нет или null — nil. Дробь, строку и bool Go не берёт.
func planInt(node *otree) (*int, bool) {
	if node == nil || node.isNull() {
		return nil, true
	}
	if node.kind != 0 {
		return nil, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(node.raw)))
	if err != nil {
		return nil, false
	}
	return &n, true
}

// planTarget — op["to"]: вид и id, как их прочтёт _container.
func planTarget(node *otree) (*opTarget, bool) {
	if !node.isObject() {
		return nil, false
	}
	kind := node.get("kind")
	if kind == nil || kind.kind != 0 {
		return nil, false
	}
	k, ok := strictString(kind.raw)
	if !ok {
		return nil, false
	}
	id, bad, ok := planID(node.get("id"))
	if !ok {
		return nil, false
	}
	return &opTarget{kind: k, id: id, bad: bad}, true
}

// refuses — операция с таким адресатом отклонит ход при любой базе: дальше Python не пойдёт.
func (t *opTarget) refuses() bool {
	return t.bad != nil || !slices.Contains([]string{"character", "npc", "container"}, t.kind)
}

// planItemOp разбирает item.* и money.*. stop — операция заведомо отклоняет ход.
func planItemOp(op *turnOp, t *otree) (stop, ok bool) {
	// KeyError, до которого обработчик доходит, не спросив базу: id первым, у item.add — item и to.
	if op.name != "item.add" && t.get("id") == nil {
		op.bad = keyMissing(op.name, "id")
		return true, true
	}
	if op.name == "item.add" && (t.get("item") == nil || t.get("to") == nil) {
		key := "item"
		if t.get("item") != nil {
			key = "to"
		}
		op.bad = keyMissing(op.name, key)
		return true, true
	}
	if op.name != "item.add" {
		id, bad, ok := planID(t.get("id"))
		if !ok {
			return false, false
		}
		if bad != nil {
			op.bad = bad
			return true, true
		}
		op.id = id
	}
	switch op.name {
	case "item.move":
		to, ok := planTarget(t.get("to"))
		if !ok {
			return false, false
		}
		if op.qty, _, ok = planQty(t.get("qty")); !ok {
			return false, false
		}
		op.to = to
		return to.refuses(), true
	case "item.remove":
		if op.qty, op.qtyText, ok = planQty(t.get("qty")); !ok {
			return false, false
		}
		return false, true
	case "item.add":
		given := t.get("item")
		if !given.isObject() {
			return false, false
		}
		to, ok := planTarget(t.get("to"))
		if !ok {
			return false, false
		}
		op.to = to
		item := &newItemOp{data: emptyObject(), tags: []string{}}
		name := given.get("name")
		if name == nil {
			item.noName = true
			op.item = item
			return to.refuses(), true
		}
		if name.kind != 0 {
			return false, false
		}
		if item.name, ok = strictString(name.raw); !ok {
			return false, false
		}
		if d := given.get("description"); d != nil && !d.isNull() {
			s, ok := strictString(d.raw)
			if !ok || d.kind != 0 {
				return false, false
			}
			item.description = &s
		}
		if d := given.get("data"); d != nil && truthy(d.value()) {
			if !d.isObject() {
				return false, false // dict() от списка пар Go не повторит
			}
			item.data = d
		}
		if tags := given.get("tags"); tags != nil && truthy(tags.value()) {
			if tags.kind != '[' {
				return false, false
			}
			for _, tag := range tags.arr {
				s, ok := strictString(tag.raw)
				if tag.kind != 0 || !ok || slices.Contains(item.tags, s) {
					return false, false // повторы Python убирает только вместе с тегами игры
				}
				item.tags = append(item.tags, s)
			}
		}
		if item.qty, _, ok = planQty(given.get("qty")); !ok {
			return false, false
		}
		op.item = item
		return to.refuses(), true
	case "money.add":
		cur := t.get("currency")
		if cur == nil || cur.kind != 0 {
			return false, false
		}
		if op.currency, ok = strictString(cur.raw); !ok {
			return false, false
		}
		amount := t.get("amount")
		if amount == nil {
			return false, false
		}
		// not amount — «Сумма не может быть нулевой»: null и false — тоже ноль.
		if !amount.isNull() && string(amount.raw) != "false" {
			n, ok := planInt(amount)
			if !ok {
				return false, false
			}
			op.amount = *n
		}
		if r := t.get("reason"); r != nil && truthy(r.value()) {
			s, ok := strictString(r.raw)
			if !ok || r.kind != 0 {
				return false, false
			}
			op.reason = s
		}
		return false, true
	}
	return false, false
}

// lock — _row: объект этой игры, запертый до конца транзакции. Отдаёт имя (у контейнера и предмета).
func (o *turnOps) lock(ctx context.Context, kind string, id uuid.UUID) (string, error) {
	table, known := opTables[kind]
	if !known {
		return "", refuseOp("Неизвестный вид объекта %s", kind)
	}
	cols := "scenario_id, name"
	if kind == "character" {
		cols = "NULL::uuid, name"
	}
	var scenario *uuid.UUID
	var name *string
	err := o.tx.QueryRow(ctx, `SELECT `+cols+` FROM `+table+` WHERE id = $1 FOR UPDATE`, id).Scan(&scenario, &name)
	missing := refuseOp("Объекта %s %s нет в этой игре", kind, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", missing
	}
	if err != nil {
		return "", err
	}
	ours, err := o.ours(ctx, kind, id, scenario)
	if err != nil {
		return "", err
	}
	if !ours {
		return "", missing
	}
	if name == nil {
		return "None", nil
	}
	return *name, nil
}

// container — _container: контейнер адресата; у персонажа и НПС — основной.
func (o *turnOps) container(ctx context.Context, to *opTarget) (uuid.UUID, error) {
	if to.bad != nil {
		return uuid.Nil, to.bad
	}
	if _, err := o.lock(ctx, to.kind, to.id); err != nil {
		return uuid.Nil, err
	}
	switch to.kind {
	case "container":
		return to.id, nil
	case "character", "npc":
		scenario := o.w.scenario
		return defaultContainer(ctx, o.tx, &scenario, to.kind+"_id", to.id)
	}
	return uuid.Nil, refuseOp("Предмет можно отдать персонажу, NPC или в контейнер")
}

// asRefusal — WalletError и ContainerError становятся отказом хода с тем же текстом.
func asRefusal(err error) error {
	var f failure
	if errors.As(err, &f) && f.status == 400 && f.problems == nil {
		return opRefusal{f.detail}
	}
	return err
}

func (o *turnOps) moveOp(ctx context.Context, op turnOp) error {
	if _, err := o.lock(ctx, "item", op.id); err != nil {
		return err
	}
	box, err := o.container(ctx, op.to)
	if err != nil {
		return err
	}
	if err := moveItem(ctx, o.tx, op.id, box, op.qty); err != nil {
		return asRefusal(err)
	}
	o.gone = append(o.gone, op.id)
	return nil
}

func (o *turnOps) removeOp(ctx context.Context, op turnOp) error {
	name, err := o.lock(ctx, "item", op.id)
	if err != nil {
		return err
	}
	link, err := linkOf(ctx, o.tx, op.id)
	if err != nil {
		return err
	}
	have := 1
	if link != nil && link.qty != 0 {
		have = link.qty
	}
	if op.qty != nil && (*op.qty <= 0 || *op.qty > have) {
		return refuseOp("«%s»: есть %d, убрать %s нельзя", name, have, op.qtyText)
	}
	if op.qty != nil && *op.qty < have {
		_, err := o.tx.Exec(ctx, `UPDATE inventory_item SET qty = $2 WHERE id = $1`, link.id, have-*op.qty)
		return err
	}
	if err := releaseItem(ctx, o.tx, op.id); err != nil {
		return err
	}
	if _, err := o.tx.Exec(ctx, `DELETE FROM game_item WHERE id = $1`, op.id); err != nil {
		return err
	}
	o.gone = append(o.gone, op.id)
	return nil
}

func (o *turnOps) addOp(ctx context.Context, op turnOp) error {
	box, err := o.container(ctx, op.to)
	if err != nil {
		return err
	}
	given := op.item
	if given.noName {
		return keyMissing(op.name, "name")
	}
	tags, err := GameTags(ctx, o.tx, o.w.scenario, given.tags)
	if err != nil {
		return err
	}
	data, _ := given.data.MarshalJSON()
	tagsRaw, _ := json.Marshal(tags)
	id := uuid.New()
	if _, err := o.tx.Exec(ctx, `INSERT INTO game_item (id, scenario_id, name, description_for_players,
		description_for_master, data, tags) VALUES ($1, $2, $3, $4, $4, $5::text::json, $6::text::json)`,
		id, o.w.scenario, given.name, given.description, string(data), string(tagsRaw)); err != nil {
		return err
	}
	if err := FrontTags(ctx, o.tx, o.w.scenario, FrontItem, id, nil, tags); err != nil {
		return err
	}
	if err := TouchEdited(ctx, o.tx, o.w.scenario); err != nil {
		return err
	}
	_, err = placeItem(ctx, o.tx, id, box, given.qty, nil)
	return asRefusal(err)
}

func (o *turnOps) moneyOp(ctx context.Context, op turnOp) error {
	if _, err := o.lock(ctx, "character", op.id); err != nil {
		return err
	}
	currencies, err := o.s.currencies(ctx, o.tx, o.w.scenario)
	if err != nil {
		return err
	}
	mv := walletMove{kind: "adjust", character: op.id, cur: op.currency, amount: op.amount, reason: op.reason, user: o.user}
	return asRefusal(applyWallet(ctx, o.tx, mv, currencies))
}

// forgetObject — forget_object: отданный или потраченный предмет уходит из всех сцен —
// из списков, подлокаций и фишек на картах.
func (s *Server) forgetObject(ctx context.Context, w *liveWorld, id uuid.UUID, extra *[]string) error {
	_, err := s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
		changed := false
		drop := func(list *[]uuid.UUID) {
			if slices.Contains(*list, id) {
				*list, changed = withoutID(*list, id), true
			}
		}
		for _, sc := range sw.scenes {
			drop(&sc.CharacterIDs)
			sides := []*sceneSide{sc.Public, sc.Private}
			for _, b := range sc.Containers {
				drop(&b.CharacterIDs)
				sides = append(sides, b.Public, b.Private)
			}
			for _, side := range sides {
				if side == nil {
					continue
				}
				drop(&side.NpcIDs)
				drop(&side.ItemIDs)
				drop(&side.ObstacleIDs)
				kept := side.Obstacles[:0:0]
				for _, ob := range side.Obstacles {
					var head struct {
						ID uuid.UUID `json:"id"`
					}
					if json.Unmarshal(ob, &head) == nil && head.ID == id {
						changed = true
						continue
					}
					kept = append(kept, ob)
				}
				if len(kept) != len(side.Obstacles) {
					side.Obstacles = kept
				}
			}
			for _, cv := range sc.Canvases {
				kept := []sceneToken{}
				for _, t := range cv.Tokens {
					if t.EntityID != id {
						kept = append(kept, t)
					}
				}
				if len(kept) != len(cv.Tokens) {
					cv.Tokens, changed = kept, true
				}
			}
		}
		return changed, nil
	}, extra)
	return err
}

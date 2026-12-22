package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Контейнеры предметов (app/services/inventory_service.py) и владение предметами
// (apply_item_ownership в app/routes/_helpers.py).
//
// Персонаж и НПС владеют контейнерами, контейнер — предметами. Предмет лежит ровно в одном
// контейнере (строка inventory_item — стопка с количеством) либо свободен. Одинаковые предметы
// одного шаблона (copied_from) складываются в одну стопку.

const defaultContainerName = "Снаряжение"

// ownedLink — предмет, который просят отдать владельцу.
type ownedLink struct {
	ItemID uuid.UUID
	Take   bool // take_from_other_owner: забрать у другого владельца
}

// readOwnedLinks — список {item_id, take_from_other_owner} из тела.
func readOwnedLinks(b *Body, name string) []ownedLink {
	raw, ok := b.fields[name]
	if !ok || isNull(raw) {
		if ok {
			b.bad(name, "list_type", "Input should be a valid list")
		}
		return nil
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		b.bad(name, "list_type", "Input should be a valid list")
		return nil
	}
	out := make([]ownedLink, 0, len(items))
	for i, m := range items {
		one := &Body{fields: m}
		one.Required("item_id")
		id := one.UUID("item_id")
		take := false
		if r, ok := m["take_from_other_owner"]; ok && !isNull(r) {
			take = one.Bool("take_from_other_owner", false)
		}
		for _, p := range one.problems {
			p.Loc = append([]any{"body", name, i}, p.Loc[1:]...)
			b.problems = append(b.problems, p)
		}
		if id != nil {
			out = append(out, ownedLink{ItemID: *id, Take: take})
		}
	}
	return out
}

// detailed — ошибка с телом detail не строкой (HTTPException(detail={...}) у Python).
type detailed struct {
	status int
	detail any
}

func (d detailed) Error() string { return fmt.Sprint(d.detail) }

func alreadyOwned(item uuid.UUID, owner map[string]any) error {
	return detailed{status: http.StatusConflict, detail: map[string]any{
		"code": "ITEM_ALREADY_OWNED", "item_id": item.String(), "owner": owner,
	}}
}

// containerOwnerPayload — кто держит контейнер, для ответа 409.
func containerOwnerPayload(ctx context.Context, tx pgx.Tx, container uuid.UUID) (map[string]any, error) {
	var name string
	var character, npc *uuid.UUID
	err := tx.QueryRow(ctx, `SELECT name, character_id, npc_id FROM inventory WHERE id = $1`, container).Scan(&name, &character, &npc)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch {
	case character != nil:
		return map[string]any{"type": "character", "id": character.String(), "name": name}, nil
	case npc != nil:
		return map[string]any{"type": "npc", "id": npc.String(), "name": name}, nil
	}
	return map[string]any{"type": "container", "id": container.String(), "name": name}, nil
}

// itemsInScenario проверяет, что все предметы есть в сценарии.
func itemsInScenario(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, links []ownedLink) error {
	if len(links) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(links))
	for i, l := range links {
		ids[i] = l.ItemID
	}
	var found []uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(id), '{}') FROM game_item WHERE id = ANY($1) AND scenario_id = $2`,
		ids, scenario).Scan(&found); err != nil {
		return err
	}
	var missing []string
	for _, id := range ids {
		if !slices.Contains(found, id) {
			missing = append(missing, id.String())
		}
	}
	if len(missing) > 0 {
		return failure{status: http.StatusBadRequest, detail: "Некоторые предметы не найдены в сценарии: " + pyList(missing)}
	}
	return nil
}

// pyList — список строк, как его печатает Python: ['a', 'b'].
func pyList(items []string) string {
	out := "["
	for i, s := range items {
		if i > 0 {
			out += ", "
		}
		out += "'" + s + "'"
	}
	return out + "]"
}

type stack struct {
	id, inventory uuid.UUID
	qty           int
	equipped      bool
}

func linkOf(ctx context.Context, tx pgx.Tx, item uuid.UUID) (*stack, error) {
	var s stack
	err := tx.QueryRow(ctx, `SELECT id, inventory_id, qty, equipped FROM inventory_item WHERE item_id = $1 LIMIT 1`, item).
		Scan(&s.id, &s.inventory, &s.qty, &s.equipped)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}

// nestedOwner — предмет, в который вложен этот (прежнее владение предмет-в-предмете).
func nestedOwner(ctx context.Context, tx pgx.Tx, item uuid.UUID) (exists bool, owner *uuid.UUID, err error) {
	err = tx.QueryRow(ctx, `SELECT owner_item_id FROM item_ownership WHERE item_id = $1 LIMIT 1`, item).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	return err == nil, owner, err
}

func uuidText(id *uuid.UUID) any {
	if id == nil {
		return nil
	}
	return id.String()
}

// releaseItem — предмет больше нигде не лежит и ничьим не числится.
func releaseItem(ctx context.Context, tx pgx.Tx, item uuid.UUID) error {
	if _, err := tx.Exec(ctx, `DELETE FROM inventory_item WHERE item_id = $1`, item); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM item_ownership WHERE item_id = $1`, item)
	return err
}

// defaultContainer — основной контейнер владельца; заводится при первом обращении.
func defaultContainer(ctx context.Context, tx pgx.Tx, scenario *uuid.UUID, column string, owner uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM inventory WHERE is_default AND `+column+` = $1 LIMIT 1`, owner).Scan(&id)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return id, err
	}
	id = uuid.New()
	_, err = tx.Exec(ctx, `INSERT INTO inventory (id, scenario_id, name, membership_token, version, changed_at, `+column+`,
		data, open_to_players, is_default, sort_order) VALUES ($1, $2, $3, $4, 1, now(), $5, '{}', false, true, 0)`,
		id, scenario, defaultContainerName, uuid.New(), owner)
	return id, err
}

// sameStack — предметы одного шаблона с теми же именем, данными и тегами складываются в стопку.
func sameStack(ctx context.Context, tx pgx.Tx, a, b uuid.UUID) (bool, error) {
	type facts struct {
		copied *uuid.UUID
		name   string
		data   *string
		tags   *string
	}
	read := func(id uuid.UUID) (facts, error) {
		var f facts
		err := tx.QueryRow(ctx, `SELECT copied_from, name, data::text, tags::text FROM game_item WHERE id = $1`, id).
			Scan(&f.copied, &f.name, &f.data, &f.tags)
		return f, err
	}
	fa, err := read(a)
	if err != nil {
		return false, err
	}
	fb, err := read(b)
	if err != nil {
		return false, err
	}
	if fa.copied == nil || fb.copied == nil || *fa.copied != *fb.copied || fa.name != fb.name {
		return false, nil
	}
	return reflect.DeepEqual(jsonObject(fa.data), jsonObject(fb.data)) && reflect.DeepEqual(jsonList(fa.tags), jsonList(fb.tags)), nil
}

func jsonList(raw *string) []any {
	var out []any
	if raw != nil {
		_ = decodeNumbers([]byte(*raw), &out)
	}
	if out == nil {
		out = []any{}
	}
	return out
}

// placeItem кладёт предмет (всю стопку) в контейнер. Если там уже есть стопка того же шаблона
// с теми же данными, количество прибавляется к ней, а строка переносимого предмета удаляется.
func placeItem(ctx context.Context, tx pgx.Tx, item, container uuid.UUID, qty *int, equipped *bool) (uuid.UUID, error) {
	var copied *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT copied_from FROM game_item WHERE id = $1`, item).Scan(&copied); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, failure{status: http.StatusBadRequest, detail: "Предмет не найден"}
		}
		return uuid.Nil, err
	}
	current, err := linkOf(ctx, tx, item)
	if err != nil {
		return uuid.Nil, err
	}
	// int(qty if qty is not None else (current.qty if current else 1) or 1): присланный 0 остаётся нулём.
	amount, worn := 1, false
	if current != nil {
		worn = current.equipped
		if current.qty != 0 {
			amount = current.qty
		}
	}
	if qty != nil {
		amount = *qty
	}
	if equipped != nil {
		worn = *equipped
	}
	if _, err := tx.Exec(ctx, `DELETE FROM item_ownership WHERE item_id = $1`, item); err != nil {
		return uuid.Nil, err
	}
	if current != nil {
		if _, err := tx.Exec(ctx, `DELETE FROM inventory_item WHERE id = $1`, current.id); err != nil {
			return uuid.Nil, err
		}
	}
	if copied != nil {
		rows, err := tx.Query(ctx, `SELECT id, item_id, qty FROM inventory_item WHERE inventory_id = $1 AND stack_key = $2
			AND item_id <> $3`, container, *copied, item)
		if err != nil {
			return uuid.Nil, err
		}
		type other struct {
			link, item uuid.UUID
			qty        int
		}
		others, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (other, error) {
			var o other
			return o, r.Scan(&o.link, &o.item, &o.qty)
		})
		if err != nil {
			return uuid.Nil, err
		}
		for _, o := range others {
			same, err := sameStack(ctx, tx, o.item, item)
			if err != nil {
				return uuid.Nil, err
			}
			if same {
				if o.qty == 0 {
					o.qty = 1
				}
				if _, err := tx.Exec(ctx, `UPDATE inventory_item SET qty = $2 WHERE id = $1`, o.link, o.qty+amount); err != nil {
					return uuid.Nil, err
				}
				if _, err := tx.Exec(ctx, `DELETE FROM game_item WHERE id = $1`, item); err != nil {
					return uuid.Nil, err
				}
				return o.item, nil
			}
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO inventory_item (id, inventory_id, item_id, qty, equipped, stack_key)
		VALUES ($1, $2, $3, $4, $5, $6)`, uuid.New(), container, item, max(1, amount), worn, copied)
	return item, err
}

// applyOwnership приводит предметы персонажа или НПС к переданному списку. Новые попадают в основной
// контейнер, уже лежащие у владельца остаются в своём, исключённые становятся свободными.
// Предмет чужого владельца без take_from_other_owner — 409.
func applyOwnership(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, column string, owner uuid.UUID, links []ownedLink) error {
	if err := itemsInScenario(ctx, tx, scenario, links); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT inv.id, l.item_id FROM inventory inv LEFT JOIN inventory_item l ON l.inventory_id = inv.id
		WHERE inv.`+column+` = $1`, owner)
	if err != nil {
		return err
	}
	mine := map[uuid.UUID]bool{}
	held := map[uuid.UUID]bool{}
	var heldOrder []uuid.UUID
	for rows.Next() {
		var inv uuid.UUID
		var item *uuid.UUID
		if err := rows.Scan(&inv, &item); err != nil {
			rows.Close()
			return err
		}
		mine[inv] = true
		if item != nil && !held[*item] {
			held[*item] = true
			heldOrder = append(heldOrder, *item)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	wanted := map[uuid.UUID]bool{}
	for _, l := range links {
		wanted[l.ItemID] = true
	}
	for _, item := range heldOrder {
		if !wanted[item] {
			if err := releaseItem(ctx, tx, item); err != nil {
				return err
			}
		}
	}
	for _, l := range links {
		if held[l.ItemID] {
			continue
		}
		link, err := linkOf(ctx, tx, l.ItemID)
		if err != nil {
			return err
		}
		nested, nestedIn, err := nestedOwner(ctx, tx, l.ItemID)
		if err != nil {
			return err
		}
		var other map[string]any
		switch {
		case link != nil && !mine[link.inventory]:
			if other, err = containerOwnerPayload(ctx, tx, link.inventory); err != nil {
				return err
			}
		case link == nil && nested:
			other = map[string]any{"type": "item", "id": uuidText(nestedIn), "name": ""}
		}
		if other != nil && !l.Take {
			return alreadyOwned(l.ItemID, other)
		}
		container, err := defaultContainer(ctx, tx, &scenario, column, owner)
		if err != nil {
			return err
		}
		if _, err := placeItem(ctx, tx, l.ItemID, container, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// applyContained — предметы внутри предмета (ItemOwnership.owner_item_id), прежняя логика.
func applyContained(ctx context.Context, tx pgx.Tx, scenario, owner uuid.UUID, links []ownedLink) error {
	if err := itemsInScenario(ctx, tx, scenario, links); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM item_ownership WHERE owner_item_id = $1`, owner); err != nil {
		return err
	}
	for _, l := range links {
		link, err := linkOf(ctx, tx, l.ItemID)
		if err != nil {
			return err
		}
		nested, nestedIn, err := nestedOwner(ctx, tx, l.ItemID)
		if err != nil {
			return err
		}
		if (link != nil || nested) && !l.Take {
			var who map[string]any
			if link != nil {
				if who, err = containerOwnerPayload(ctx, tx, link.inventory); err != nil {
					return err
				}
			} else {
				who = map[string]any{"type": "item", "id": uuidText(nestedIn), "name": ""}
			}
			return alreadyOwned(l.ItemID, who)
		}
		if err := releaseItem(ctx, tx, l.ItemID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO item_ownership (id, item_id, owner_item_id, qty, equipped)
			VALUES ($1, $2, $3, 1, false)`, uuid.New(), l.ItemID, owner); err != nil {
			return err
		}
	}
	return nil
}

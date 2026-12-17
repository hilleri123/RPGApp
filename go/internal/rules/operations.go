package rules

// Kind — чей объект меняет операция.
type Kind string

const (
	Character Kind = "character"
	NPC       Kind = "npc"
	Item      Kind = "item"
	Obstacle  Kind = "obstacle"
	SceneKind Kind = "scene"
	Box       Kind = "container"
)

func (t *Turn) op(name string, fields map[string]any) {
	fields["op"] = name
	t.ops = append(t.ops, noNulls(fields).(map[string]any))
}

func (t *Turn) on(name string, kind Kind, id string, fields map[string]any) {
	fields["kind"], fields["id"] = kind, id
	t.op(name, fields)
}

// Set записывает значение по пути внутри data.
func (t *Turn) Set(kind Kind, id string, value any, path ...string) {
	t.on("data.set", kind, id, map[string]any{"path": path, "value": value})
}

// Add прибавляет к числу по пути внутри data. Нет числа — считает от нуля.
func (t *Turn) Add(kind Kind, id string, by int, path ...string) {
	t.on("data.add", kind, id, map[string]any{"path": path, "by": by})
}

// Unset убирает поле из data.
func (t *Turn) Unset(kind Kind, id string, path ...string) {
	t.on("data.unset", kind, id, map[string]any{"path": path})
}

func (t *Turn) AddTag(kind Kind, id string, tags ...string) {
	t.on("tags.add", kind, id, map[string]any{"tags": tags})
}

func (t *Turn) RemoveTag(kind Kind, id string, tags ...string) {
	t.on("tags.remove", kind, id, map[string]any{"tags": tags})
}

// SetTags заменяет теги целиком. Пустой список снимает все.
func (t *Turn) SetTags(kind Kind, id string, tags []string) {
	if tags == nil {
		tags = []string{}
	}
	t.on("tags.set", kind, id, map[string]any{"tags": tags})
}

// Place — куда положить предмет: персонажу или NPC (в основной контейнер) или в сам контейнер.
type Place struct {
	Kind Kind   `json:"kind"`
	ID   string `json:"id"`
}

// MoveItem передаёт qty штук из стопки, 0 — всю стопку.
func (t *Turn) MoveItem(item string, qty int, to Place) {
	t.op("item.move", withQty(map[string]any{"id": item, "to": to}, qty))
}

// RemoveItem тратит qty штук из стопки, 0 — предмет исчезает целиком.
func (t *Turn) RemoveItem(item string, qty int) {
	t.op("item.remove", withQty(map[string]any{"id": item}, qty))
}

type NewItem struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Data        map[string]any `json:"data,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
	Qty         int            `json:"qty,omitempty"`
}

func (t *Turn) AddItem(item NewItem, to Place) {
	t.op("item.add", map[string]any{"item": item, "to": to})
}

func withQty(fields map[string]any, qty int) map[string]any {
	if qty > 0 {
		fields["qty"] = qty
	}
	return fields
}

// Money начисляет персонажу валюту, отрицательная сумма списывает. Не хватает — ядро отклонит ход.
func (t *Turn) Money(character, currency string, amount int, reason string) {
	t.op("money.add", map[string]any{"id": character, "currency": currency, "amount": amount, "reason": reason})
}

// Line — строка летописи сценария. Вид строки знают и правила, и ядро, когда её показывают.
type Line struct {
	Kind        string         `json:"kind"`
	Text        string         `json:"text"`
	SubjectKind Kind           `json:"subject_kind,omitempty"`
	SubjectID   string         `json:"subject_id,omitempty"`
	Payload     map[string]any `json:"payload"`
}

func (t *Turn) Chronicle(line Line) {
	if line.Payload == nil {
		line.Payload = map[string]any{}
	}
	t.op("chronicle.add", map[string]any{"line": line})
}

// ── журнал за столом ────────────────────────────────────────────────────────

func (t *Turn) Log(text string, tags ...string) {
	event := map[string]any{"log_type": "action_text", "text": text}
	if len(tags) > 0 {
		event["tags"] = tags
	}
	t.logs = append(t.logs, event)
}

// RollLog — бросок в журнале. По этой же строке ядро сохраняет его в историю бросков.
type RollLog struct {
	Title, Kind, Seed, Outcome string
	Total                      int
	Meta                       map[string]any
}

func (t *Turn) LogRoll(roll Roll, line RollLog) {
	event := map[string]any{
		"log_type": "roll", "title": line.Title, "dice": roll.Dice, "total": line.Total,
		"seed": line.Seed, "roll_kind": line.Kind, "meta": line.Meta,
	}
	if line.Outcome != "" {
		event["outcome"] = line.Outcome
	}
	t.logs = append(t.logs, event)
}

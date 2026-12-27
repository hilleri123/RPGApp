package rules

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Sheet — карточка: персонаж, NPC, предмет или сцена в одной системе правил.
type Sheet struct {
	// Fields — из чего экран собирает карточку: справочники и пределы.
	Fields any
	// Blank — data новой карточки.
	Blank any
	// Check разбирает присланное и возвращает data, которая ляжет в базу.
	Check func(*Check) any
	// Options — что можно выбрать в карточке при нынешних классе и уровне.
	Options func(context map[string]any) any
	// HTML — карточка для PDF сценария. Пусто — показать нечего.
	HTML func(data map[string]any) string
	// Adopt берёт карточку, заполненную по правилам from: у родственных игр поля общие.
	// nil — перенять нечего, карточка начнётся с чистого листа.
	Adopt func(from string, data map[string]any) any
}

// Wallet — кошелёк с одной валютой. Годится системам, у которых своих денег в правилах нет.
func Wallet() Sheet {
	return Sheet{
		Fields: Fields(map[string]any{"currencies": []any{map[string]any{"id": "coin", "title": "Монеты", "rate": 1}}}),
		Blank:  Fields(map[string]any{"balances": map[string]any{}}),
	}
}

// Check — проверка одной карточки. Ошибка не даёт сохранить, предупреждение только видно.
type Check struct {
	Data   map[string]any
	Tags   []string
	Issues []Issue
}

func (c *Check) Error(path, format string, args ...any) { c.add("error", path, format, args...) }
func (c *Check) Warn(path, format string, args ...any)  { c.add("warning", path, format, args...) }

func (c *Check) add(level, path, format string, args ...any) {
	full := "data"
	if path != "" {
		full += "." + path
	}
	c.Issues = append(c.Issues, Issue{Path: full, Message: fmt.Sprintf(format, args...), Level: level})
}

func (c *Check) Failed() bool {
	return slices.ContainsFunc(c.Issues, func(i Issue) bool { return i.Level == "error" })
}

// Read раскладывает data в структуру по одному полю, чтобы назвать то, которое не подошло.
// Чего не прислали, то остаётся в структуре как было: так задают умолчания.
func (c *Check) Read(into any) bool {
	for _, key := range slices.Sorted(maps.Keys(c.Data)) {
		if err := convert(map[string]any{key: c.Data[key]}, into); err != nil {
			c.Error(key, "Поле заполнено не так, как ждут правила")
		}
	}
	return !c.Failed()
}

// Number — целое, которое могли прислать и строкой, и дробью: "7", 7.0.
type Number int

func (n *Number) UnmarshalJSON(raw []byte) error {
	var value any
	if err := decode(raw, &value); err != nil || value == nil {
		return err
	}
	whole, ok := ParseInt(value)
	if !ok {
		return fmt.Errorf("не число: %s", raw)
	}
	*n = Number(whole)
	return nil
}

// Card — просьба ядра про карточку.
type Card struct {
	System  string         `json:"system"`
	Entity  string         `json:"entity"`
	Kind    string         `json:"kind"` // schema, init, options, validate
	Data    map[string]any `json:"data"`
	Tags    []string       `json:"tags"`
	Context map[string]any `json:"context"`
}

type checked struct {
	OK     bool    `json:"ok"`
	Issues []Issue `json:"issues"`
	Result *body   `json:"result"` // null — карточку не разобрать, сохранять можно только как прислали
}

type body struct {
	Data any      `json:"data"`
	Tags []string `json:"tags"`
}

// Card отвечает на просьбу про карточку. У чего в системе нет своих полей, то принимается как есть.
func (b *Book) Card(ask Card) (any, error) {
	system, ok := b.systems[ask.System]
	if !ok {
		return nil, fmt.Errorf("%w: нет системы %s", ErrUnknown, ask.System)
	}
	sheet := system.Sheets[ask.Entity]
	switch ask.Kind {
	case "schema":
		return orEmpty(sheet.Fields), nil
	case "init":
		return orEmpty(sheet.Blank), nil
	case "options":
		if sheet.Options == nil {
			return orEmpty(nil), nil
		}
		return noNulls(sheet.Options(ask.Context)), nil
	case "validate":
		if sheet.Check == nil {
			return checked{OK: true, Issues: []Issue{}, Result: &body{orEmpty(ask.Data), ask.Tags}}, nil
		}
		c := &Check{Data: ask.Data, Tags: ask.Tags, Issues: []Issue{}}
		var out checked
		if data := sheet.Check(c); data != nil {
			out.Result = &body{data, c.Tags}
		}
		out.OK, out.Issues = !c.Failed(), c.Issues
		return noNulls(out), nil
	}
	return nil, fmt.Errorf("%w: %s", ErrUnknown, ask.Kind)
}

func orEmpty(value any) any {
	if m, isMap := value.(map[string]any); value == nil || isMap && m == nil {
		return map[string]any{}
	}
	return value
}

// Fields готовит справочник карточки один раз: он большой, а меняется только вместе с кодом.
func Fields(value any) json.RawMessage {
	raw, err := json.Marshal(noNulls(value))
	if err != nil {
		panic(err)
	}
	return raw
}

// Printed — карточка, которую надо показать в PDF сценария.
type Printed struct {
	Entity string         `json:"entity"`
	Data   map[string]any `json:"data"`
}

// Print собирает карточки для PDF сценария. Ответы — в порядке вопросов, пусто — показать нечего.
func (b *Book) Print(ask struct {
	System string    `json:"system"`
	Cards  []Printed `json:"cards"`
}) ([]string, error) {
	system, ok := b.systems[ask.System]
	if !ok {
		return nil, fmt.Errorf("%w: нет системы %s", ErrUnknown, ask.System)
	}
	out := make([]string, len(ask.Cards))
	for i, card := range ask.Cards {
		if html := system.Sheets[card.Entity].HTML; html != nil {
			out[i] = html(card.Data)
		}
	}
	return out, nil
}

// Foreign — карточка, которую переводят на другие правила. From — по каким она заполнена.
type Foreign struct {
	Entity string         `json:"entity"`
	From   string         `json:"from"`
	Data   map[string]any `json:"data"`
}

// Convert отдаёт data карточек для новых правил. Ответы — в порядке вопросов.
func (b *Book) Convert(ask struct {
	System string    `json:"system"`
	Cards  []Foreign `json:"cards"`
}) ([]any, error) {
	system, ok := b.systems[ask.System]
	if !ok {
		return nil, fmt.Errorf("%w: нет системы %s", ErrUnknown, ask.System)
	}
	out := make([]any, len(ask.Cards))
	for i, card := range ask.Cards {
		sheet := system.Sheets[card.Entity]
		if sheet.Adopt != nil {
			if data := sheet.Adopt(card.From, card.Data); data != nil {
				out[i] = noNulls(data)
				continue
			}
		}
		out[i] = orEmpty(sheet.Blank)
	}
	return out, nil
}

// Offer — кнопка хода в сцене.
type Offer struct {
	Title       string
	Description string
	// Кому она нужна. Без отметок — и мастеру, и игрокам.
	MasterOnly, PlayerOnly bool
}

// Offered — какие ходы доступны в сцене: ключ — роль.
func (b *Book) Offered(system string, scene *Scene) (map[string][]map[string]any, error) {
	s, ok := b.systems[system]
	if !ok {
		return nil, fmt.Errorf("%w: нет системы %s", ErrUnknown, system)
	}
	out := map[string][]map[string]any{"gm": {}, "player": {}, "initiator": {}}
	for _, action := range append(slices.Clone(s.Actions), b.common...) {
		offer, ok := action.Offer(scene)
		if !ok {
			continue
		}
		roles := []string{"player", "gm"}
		if offer.MasterOnly {
			roles = roles[1:]
		} else if offer.PlayerOnly {
			roles = roles[:1]
		}
		for _, role := range roles {
			out[role] = append(out[role], map[string]any{
				"key": action.Key(), "title": offer.Title, "description": offer.Description, "roles": roles,
			})
		}
	}
	return out, nil
}

// ── итоги игры ──────────────────────────────────────────────────────────────

type (
	// Played — завершённый ход, каким он лежит в базе. Names — имена всех, кто есть в сценарии, по id.
	Played struct {
		ActionKey string    `json:"actionKey"`
		Workflow  *Workflow `json:"workflow"`
		Names     Names     `json:"-"`
	}
	// Entry — ход в PDF с итогами. Seeds — рисунки бросков: по ним ядро узнаёт время.
	Entry struct {
		Title string   `json:"title"`
		Lines []string `json:"lines"`
		Seeds []string `json:"roll_seeds"`
	}
	Names map[string]string
	// Row — строка о персонаже: «Уровень» и «3, опыт 5».
	Row [2]string

	Summary struct {
		System     string   `json:"system"`
		Names      Names    `json:"names"`
		Actions    []Played `json:"actions"`
		Characters []Object `json:"characters"`
	}
	Told struct {
		Actions    []*Entry `json:"actions"` // null — в итоги ход не идёт
		Characters [][]Row  `json:"characters"`
	}
)

// Tell описывает сыгранное для итогов.
func (b *Book) Tell(ask Summary) (out Told, err error) {
	s, ok := b.systems[ask.System]
	if !ok {
		return out, fmt.Errorf("%w: нет системы %s", ErrUnknown, ask.System)
	}
	out = Told{Actions: make([]*Entry, len(ask.Actions)), Characters: make([][]Row, len(ask.Characters))}
	for i, played := range ask.Actions {
		if played.Names = ask.Names; s.TellAction != nil && played.Workflow != nil {
			out.Actions[i] = s.TellAction(played)
		}
	}
	for i, hero := range ask.Characters {
		if s.TellCharacter != nil {
			out.Characters[i] = s.TellCharacter(hero)
		}
	}
	return noNulls(out).(Told), nil
}

var link = regexp.MustCompile(`\[//[a-z_]+:([0-9a-fA-F-]{36})(?:\|([^\]]*))?\]`)

// Clean заменяет ссылки «[//npc:id|Подпись]» именами и убирает лишние пробелы.
func (n Names) Clean(text string) string {
	text = link.ReplaceAllStringFunc(text, func(whole string) string {
		found := link.FindStringSubmatch(whole)
		if found[2] != "" {
			return found[2]
		}
		return n[strings.ToLower(found[1])]
	})
	return strings.Join(strings.Fields(text), " ")
}

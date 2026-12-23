package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Шаг хода у сервиса правил (app/rules/client.py, RulesClient.turn). Кости бросает ядро: правила
// просят бросок, ядро бросает по рисунку игрока и спрашивает тот же шаг снова.

const turnRounds = 5 // MAX_ROUNDS: больше — правила зациклились

var errEndlessRolls = errors.New("правила без конца просят броски")

// turnAnswer — TurnResult. Workflow и списки остаются байтами: ядро хранит их, не заглядывая внутрь.
type turnAnswer struct {
	OK             bool              `json:"ok"`
	Issues         json.RawMessage   `json:"issues"`
	Workflow       json.RawMessage   `json:"workflow"`
	ParticipantIDs []any             `json:"participantIds"`
	Operations     []json.RawMessage `json:"operations"`
	LogEvents      []json.RawMessage `json:"logEvents"`
	CanClose       bool              `json:"can_close"`
}

// check — проверка TurnResult у pydantic: issues, operations и logEvents — списки объектов.
func (a *turnAnswer) check() error {
	objects := func(list []json.RawMessage) bool {
		for _, v := range list {
			if t := bytes.TrimSpace(v); len(t) == 0 || t[0] != '{' {
				return false
			}
		}
		return true
	}
	var issues []json.RawMessage
	if t := bytes.TrimSpace(a.Issues); len(t) > 0 && !isNull(t) {
		if json.Unmarshal(t, &issues) != nil || !objects(issues) {
			return errors.New("правила: issues не список объектов")
		}
	} else if isNull(t) {
		return errors.New("правила: issues = null")
	}
	if !objects(a.Operations) || !objects(a.LogEvents) {
		return errors.New("правила: операции или журнал не список объектов")
	}
	return nil
}

type rollAsk struct {
	ID         string `json:"id"`
	Expression string `json:"expression"`
	Seed       string `json:"seed"`
	Salt       string `json:"salt"`
}

// Turn — один шаг хода. Ошибка — правила не ответили (RulesUnavailable): ничего не записано.
func (rl *Rules) Turn(ctx context.Context, media *Media, system, kind string, payload map[string]any) (json.RawMessage, error) {
	if rl == nil {
		return nil, rulesDown
	}
	ctx, cancel := context.WithTimeout(ctx, turnTimeout)
	defer cancel()
	images := turnImages{}
	request := make(map[string]any, len(payload)+3)
	for k, v := range payload {
		request[k] = v
	}
	request["system"], request["kind"], request["input"] = system, kind, images.hide(payload["input"])
	rolls := map[string]any{}
	for range turnRounds {
		request["rolls"] = rolls
		raw, err := rl.post(ctx, "/turn", request)
		if err != nil {
			return nil, err
		}
		var asked struct {
			Need []rollAsk `json:"need"`
		}
		if err := json.Unmarshal(raw, &asked); err != nil {
			return nil, err
		}
		if len(asked.Need) == 0 {
			return images.show(raw), nil
		}
		for _, ask := range asked.Need {
			done, err := rollAsked(media, images.reveal(ask.Seed), ask)
			if err != nil {
				return nil, err
			}
			rolls[ask.ID] = done
		}
	}
	return nil, errEndlessRolls
}

// turnImages — _Images: рисунок броска весит сотни килобайт, правилам вместо него уходит метка.
type turnImages map[string]string

func (im turnImages) hide(node any) any {
	switch x := node.(type) {
	case string:
		if strings.HasPrefix(x, "data:image") {
			sum := sha256.Sum256([]byte(x))
			mark := "image:" + hex.EncodeToString(sum[:])
			im[mark] = x
			return mark
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, v := range x {
			out[k] = im.hide(v)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = im.hide(v)
		}
		return out
	}
	return node
}

func (im turnImages) reveal(s string) string {
	if v, ok := im[s]; ok {
		return v
	}
	return s
}

// show возвращает рисунки в ответ. Метка — шестнадцатеричная строка, в JSON она пишется без
// экранирования, поэтому её значение можно заменить прямо в байтах, не трогая порядок ключей.
func (im turnImages) show(raw json.RawMessage) json.RawMessage {
	for mark, image := range im {
		quoted, _ := json.Marshal(mark)
		if !bytes.Contains(raw, quoted) {
			continue
		}
		full, _ := json.Marshal(image)
		raw = bytes.ReplaceAll(raw, quoted, full)
	}
	return raw
}

var diceTerm = regexp.MustCompile(`(?i)(\d+)\s*d\s*(\d+)`)

// maxDice — сверх этого Python бросал бы до исчерпания памяти; правила столько не просят.
const maxDice = 1000

// rollFromSeed — roll_from_seed без модификаторов: кубы random.Random(seed) по каждому члену выражения.
func rollFromSeed(seed, expression string) (dice, sides []int, err error) {
	type term struct{ count, die int }
	var terms []term
	for _, m := range diceTerm.FindAllStringSubmatch(expression, -1) {
		count, e1 := strconv.Atoi(m[1])
		die, e2 := strconv.Atoi(m[2])
		if e1 != nil || e2 != nil {
			return nil, nil, fmt.Errorf("кубы %q", expression)
		}
		terms = append(terms, term{count, die})
	}
	if len(terms) == 0 {
		terms = []term{{2, 6}}
	}
	rng := newPyRandom(seed)
	dice, sides = []int{}, []int{}
	for _, t := range terms {
		if t.count > maxDice || len(dice)+t.count > maxDice {
			return nil, nil, fmt.Errorf("слишком много кубов: %q", expression)
		}
		if t.count > 0 && t.die < 1 {
			return nil, nil, fmt.Errorf("пустой куб: %q", expression) // randint(1, 0) у Python — ValueError
		}
		for range t.count {
			dice = append(dice, rng.randint(1, t.die))
			sides = append(sides, t.die)
		}
	}
	return dice, sides, nil
}

// rollAsked — _roll: соль даёт от одного рисунка разные кубы, каждому участнику свои.
func rollAsked(media *Media, seed string, ask rollAsk) (map[string]any, error) {
	salted := seed
	if ask.Salt != "" {
		salted = seed + ":" + ask.Salt
	}
	dice, sides, err := rollFromSeed(salted, ask.Expression)
	if err != nil {
		return nil, err
	}
	total := 0
	for _, d := range dice {
		total += d
	}
	sum := sha256.Sum256([]byte(salted))
	gesture, image, err := media.storeSeedImage(seed)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"expression": ask.Expression, "dice": dice, "dice_sides": sides, "total": total,
		"seed_hash": hex.EncodeToString(sum[:])[:16], "gesture": gesture, "seed_image": image,
	}, nil
}

var seedDataURL = regexp.MustCompile(`(?is)^data:(image/[\w+.-]+);base64,(.+)$`)

// storeSeedImage — store_seed_image: рисунок под MEDIA_ROOT/rolls/{hash}.png. Отвечает хэшем
// рисунка (пусто без seed) и путём файла (nil, если seed не картинка).
func (m *Media) storeSeedImage(seed string) (string, *string, error) {
	if seed == "" {
		return "", nil, nil
	}
	sum := sha256.Sum256([]byte(seed))
	h := hex.EncodeToString(sum[:])[:32]
	found := seedDataURL.FindStringSubmatch(strings.TrimSpace(seed))
	if found == nil {
		return h, nil, nil
	}
	payload, ok := pyB64decode(found[2])
	if !ok {
		return h, nil, nil
	}
	ext := "bin"
	if strings.Contains(strings.ToLower(found[1]), "png") {
		ext = "png"
	}
	dir := filepath.Join(m.Root, "rolls")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, err
	}
	dest := filepath.Join(dir, h+"."+ext)
	if _, err := os.Stat(dest); os.IsNotExist(err) {
		if err := os.WriteFile(dest, payload, 0o644); err != nil {
			return "", nil, err
		}
	}
	rel := "rolls/" + h + "." + ext
	return h, &rel, nil
}

// pyB64decode — base64.b64decode(validate=False): чужие знаки отбрасываются, отступ обязателен.
func pyB64decode(s string) ([]byte, bool) {
	var clean strings.Builder
	for _, r := range s {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/' || r == '=' {
			clean.WriteRune(r)
		}
	}
	text := clean.String()
	// Данные кончаются на первом полном блоке с '=': дальше Python не читает.
	if i := strings.Index(text, "="); i >= 0 {
		end := i
		for end < len(text) && text[end] == '=' {
			end++
		}
		text = text[:end]
	}
	out, err := base64.StdEncoding.DecodeString(text)
	return out, err == nil
}

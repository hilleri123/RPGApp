package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// Модели pydantic для того, что Go отдаёт как есть из документа стола: Python читает документ
// моделью и пишет её model_dump(mode="json"). Модель здесь — список полей в порядке объявления с
// умолчаниями. Лишние ключи pydantic отбрасывает, недостающие берёт из умолчаний, а значения
// приводит к своему виду: uuid строчными буквами, float с точкой.
//
// Всё, где приведение меняет само значение (время с +00:00, url без пути, число вместо строки),
// Go не повторяет, а отвечает errUnsure. Кто зовёт, отдаёт тогда ответ Python.

var errUnsure = errors.New("значение не в том виде, в каком его пишет pydantic")

type pyType interface {
	conv(raw json.RawMessage) (json.RawMessage, error)
}

type pyKind int

const (
	kStr pyKind = iota
	kInt
	kFloat
	kBool
	kUUID
	kTime
	kURL
	kEmail
	kAny
	kDict
)

type pyScalar struct{ kind pyKind }

type pyLiteral []string

type pyOptional struct{ t pyType }

type pyListOf struct{ t pyType }

// pyMapOf — dict[str, T]: ключи как есть и по порядку, значения по модели.
type pyMapOf struct{ t pyType }

type pyField struct {
	name string
	t    pyType
	def  string // JSON умолчания; "" — поле обязательно (или умолчание считается заново: now, uuid4)
}

type pyModel struct{ fields []pyField }

var (
	tStr   = pyScalar{kStr}
	tInt   = pyScalar{kInt}
	tFloat = pyScalar{kFloat}
	tBool  = pyScalar{kBool}
	tUUID  = pyScalar{kUUID}
	tTime  = pyScalar{kTime}
	tURL   = pyScalar{kURL}
	tEmail = pyScalar{kEmail}
	tAny   = pyScalar{kAny}
	tDict  = pyScalar{kDict}
)

func optOf(t pyType) pyType  { return pyOptional{t} }
func listOf(t pyType) pyType { return pyListOf{t} }

func field(name string, t pyType, def string) pyField { return pyField{name, t, def} }

const required = ""

func jsonKind(raw json.RawMessage) byte {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	if len(raw) == 0 {
		return 0
	}
	return raw[0]
}

func compact(raw json.RawMessage) (json.RawMessage, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, errUnsure
	}
	return buf.Bytes(), nil
}

var (
	pyIntText  = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	pyTimeText = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{6})?(Z|[+-]\d{2}:\d{2})?$`)
	// url, который HttpUrl оставит как есть: хост строчными, путь есть, без точек-сегментов и
	// символов, которые pydantic перекодирует.
	pyURLText   = regexp.MustCompile(`^(https?)://([a-z0-9]([a-z0-9.-]*[a-z0-9])?)(:[1-9][0-9]{0,4})?(/[A-Za-z0-9._~!$&'()*+,;=:@%/-]*)(\?[A-Za-z0-9._~!$&()*+,;=:@%/?-]*)?$`)
	pyEmailText = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+/=?^_{|}~-]+(\.[A-Za-z0-9!#$%&'*+/=?^_{|}~-]+)*@[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	pyIPv4Text  = regexp.MustCompile(`^(0|[1-9][0-9]{0,2})(\.(0|[1-9][0-9]{0,2})){3}$`)
)

func stringOf(raw json.RawMessage) (string, error) {
	if jsonKind(raw) != '"' {
		return "", errUnsure
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", errUnsure
	}
	return s, nil
}

func canonURL(s string) bool {
	if len(s) > 2083 {
		return false
	}
	m := pyURLText.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	scheme, host, port, path := m[1], m[2], m[4], m[5]
	if scheme == "http" && port == ":80" || scheme == "https" && port == ":443" {
		return false
	}
	if p, _ := strconv.Atoi(strings.TrimPrefix(port, ":")); p > 65535 {
		return false
	}
	labels := strings.Split(host, ".")
	last := labels[len(labels)-1]
	if last != "" && (last[0] >= '0' && last[0] <= '9') && !pyIPv4Text.MatchString(host) {
		return false
	}
	if strings.Contains(host, "xn--") || strings.Contains(strings.ToLower(s), "%2e") {
		return false
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return !strings.Contains(s, "%") || canonPercent(s)
}

// canonPercent — %XX с заглавными цифрами: строчные pydantic оставляет, но проверять их не будем.
func canonPercent(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		if i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2]) {
			return false
		}
	}
	return true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'F'
}

func (p pyScalar) conv(raw json.RawMessage) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	switch p.kind {
	case kStr:
		if _, err := stringOf(raw); err != nil {
			return nil, err
		}
		return compact(raw)
	case kInt:
		if !pyIntText.Match(raw) || string(raw) == "-0" {
			return nil, errUnsure
		}
		return raw, nil
	case kFloat:
		k := jsonKind(raw)
		if k != '-' && (k < '0' || k > '9') {
			return nil, errUnsure
		}
		f, err := strconv.ParseFloat(string(raw), 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, errUnsure
		}
		return pyFloat(f).MarshalJSON()
	case kBool:
		if s := string(raw); s != "true" && s != "false" {
			return nil, errUnsure
		}
		return raw, nil
	case kUUID:
		s, err := stringOf(raw)
		if err != nil || len(s) != 36 {
			return nil, errUnsure
		}
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, errUnsure
		}
		return json.Marshal(id.String())
	case kTime:
		s, err := stringOf(raw)
		if err != nil || !pyTimeText.MatchString(s) || strings.Contains(s, ".000000") ||
			strings.HasSuffix(s, "+00:00") || strings.HasSuffix(s, "-00:00") {
			return nil, errUnsure
		}
		return compact(raw)
	case kURL:
		s, err := stringOf(raw)
		if err != nil || !canonURL(s) {
			return nil, errUnsure
		}
		return compact(raw)
	case kEmail:
		s, err := stringOf(raw)
		if err != nil || !pyEmailText.MatchString(s) {
			return nil, errUnsure
		}
		return compact(raw)
	case kDict:
		if jsonKind(raw) != '{' {
			return nil, errUnsure
		}
		return compact(raw)
	}
	if !json.Valid(raw) {
		return nil, errUnsure
	}
	return compact(raw)
}

func (l pyLiteral) conv(raw json.RawMessage) (json.RawMessage, error) {
	s, err := stringOf(raw)
	if err != nil {
		return nil, err
	}
	for _, v := range l {
		if v == s {
			return json.Marshal(s)
		}
	}
	return nil, errUnsure
}

func (o pyOptional) conv(raw json.RawMessage) (json.RawMessage, error) {
	if string(bytes.TrimSpace(raw)) == "null" {
		return json.RawMessage("null"), nil
	}
	return o.t.conv(raw)
}

func (l pyListOf) conv(raw json.RawMessage) (json.RawMessage, error) {
	if jsonKind(raw) != '[' {
		return nil, errUnsure
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errUnsure
	}
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, it := range items {
		v, err := l.t.conv(it)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(v)
	}
	buf.WriteByte(']')
	return buf.Bytes(), nil
}

func (m pyMapOf) conv(raw json.RawMessage) (json.RawMessage, error) {
	if jsonKind(raw) != '{' {
		return nil, errUnsure
	}
	pairs := parseOrderedRaw(raw)
	out := make(ordered, 0, len(pairs))
	seen := map[string]int{}
	for _, p := range pairs {
		v, err := m.t.conv(p.val)
		if err != nil {
			return nil, err
		}
		// В словаре Python повтор ключа остаётся на месте первого, со значением последнего.
		if i, ok := seen[p.key]; ok {
			out[i].val = v
			continue
		}
		seen[p.key] = len(out)
		out = append(out, kv{p.key, v})
	}
	return json.Marshal(out)
}

// conv — модель: поля по порядку объявления, недостающие — умолчанием, лишние отброшены.
func (m *pyModel) conv(raw json.RawMessage) (json.RawMessage, error) {
	if jsonKind(raw) != '{' {
		return nil, errUnsure
	}
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, errUnsure
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, f := range m.fields {
		var v json.RawMessage
		if got, ok := in[f.name]; ok {
			conv, err := f.t.conv(got)
			if err != nil {
				return nil, err
			}
			v = conv
		} else if f.def != required {
			v = json.RawMessage(f.def)
		} else {
			return nil, errUnsure
		}
		if i > 0 {
			buf.WriteByte(',')
		}
		key, _ := json.Marshal(f.name)
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(v)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// hidePrivateRaw — hide_private_fields: у игрока нет текста для мастера и контактов людей ни в
// одном объекте, на любой глубине, хоть в data.
func hidePrivateRaw(raw json.RawMessage) json.RawMessage {
	switch jsonKind(raw) {
	case '{':
		pairs := parseOrderedRaw(raw)
		out := make(ordered, 0, len(pairs))
		for _, p := range pairs {
			switch p.key {
			case "email", "telegram_id":
				out = append(out, kv{p.key, json.RawMessage("null")})
			case "description_for_master":
				out = append(out, kv{p.key, json.RawMessage(`""`)})
			default:
				out = append(out, kv{p.key, hidePrivateRaw(p.val)})
			}
		}
		b, _ := json.Marshal(out)
		return b
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return raw
		}
		parts := make([][]byte, len(items))
		for i, it := range items {
			parts[i] = hidePrivateRaw(it)
		}
		return append(append([]byte{'['}, bytes.Join(parts, []byte{','})...), ']')
	}
	return raw
}

// ── модели стола ────────────────────────────────────────────────────────────────

var (
	mUser = &pyModel{[]pyField{
		field("email", optOf(tEmail), "null"),
		field("full_name", optOf(tStr), "null"),
		field("id", tUUID, required),
		field("is_admin", tBool, "false"),
		field("can_be_master", tBool, "false"),
		field("is_active", tBool, "true"),
		field("telegram_id", optOf(tInt), "null"),
		field("icon_url", optOf(tURL), "null"),
		field("img_url", optOf(tURL), "null"),
	}}

	mGameItemOut      = &pyModel{}
	mContainerItemOut = &pyModel{}
	mItemContainerOut = &pyModel{}
	mPlayerCharacter  = &pyModel{}
	mPlayerWithHero   = &pyModel{}

	mSettings = &pyModel{[]pyField{
		field("show_action_to_everyone", tBool, "false"),
		field("merge_scenes_for_players", tBool, "false"),
		field("audio_mode", pyLiteral{"local", "observer"}, `"local"`),
		field("hide_audio_name", tBool, "true"),
		field("allow_character_swap", tBool, "false"),
		field("edit_scenario", tBool, "false"),
		field("master_filter_tags", listOf(tStr), "[]"),
		field("session_tags", listOf(tStr), "[]"),
	}}

	mAudioPlayer = &pyModel{[]pyField{
		field("current_entry_id", optOf(tUUID), "null"),
		field("playing", tBool, "false"),
		field("volume", tFloat, "1.0"),
		field("position_sec", tFloat, "0.0"),
		field("position_at", optOf(tTime), "null"),
		field("via", pyLiteral{"web", "jitsi"}, `"web"`),
	}}

	mObserver = &pyModel{[]pyField{
		field("code", tStr, required),
		field("scene_id", optOf(tUUID), "null"),
		field("location_id", optOf(tUUID), "null"),
	}}

	mTimelineEvent = &pyModel{[]pyField{
		field("id", tUUID, required),
		field("kind", tStr, required),
		field("title", tStr, required),
		field("occurred_at", tTime, required),
		field("scene_id", optOf(tUUID), "null"),
		field("story_beat_id", optOf(tUUID), "null"),
		field("payload", tDict, "{}"),
	}}

	// SessionTimelineInner из документа; наружу идёт SessionTimeline с пустым scene_times.
	mTimelineInner = &pyModel{[]pyField{
		field("scenario_started_at", optOf(tTime), "null"),
		field("current_time", optOf(tTime), "null"),
		field("events", listOf(mTimelineEvent), "[]"),
	}}

	mNote = &pyModel{[]pyField{
		field("name", tStr, required),
		field("text", optOf(tStr), "null"),
		field("allowed_character_shown_json", optOf(listOf(tUUID)), "null"),
		field("icon_url", optOf(tURL), "null"),
		field("img_url", optOf(tURL), "null"),
		field("tags", optOf(listOf(tStr)), "null"),
		field("is_checked", tBool, "false"),
		field("owner_user_id", optOf(tUUID), "null"),
		field("owner_role", optOf(pyLiteral{"master", "player"}), "null"),
		field("parent_note_id", optOf(tUUID), "null"),
		field("sort_order", tInt, "0"),
		field("card_version", optOf(tStr), "null"),
		field("id", tUUID, required),
		field("character_shown", optOf(listOf(tUUID)), "null"),
		field("source_entity_id", optOf(tUUID), "null"),
	}}

	mNoteShown = &pyModel{[]pyField{
		field("id", tUUID, required),
		field("dt", tTime, required),
		field("notif_type", pyLiteral{"note_shown"}, `"note_shown"`),
		field("initiator_id", tUUID, required),
		field("recipients", listOf(tUUID), required),
		field("readed_by", listOf(tUUID), "[]"),
		field("note", mNote, required),
	}}

	mDispatch = &pyModel{[]pyField{
		field("id", tUUID, required),
		field("sent_at", tTime, required),
		field("sender_id", tUUID, required),
		field("sender_role", pyLiteral{"master", "player"}, required),
		field("sender_name", optOf(tStr), "null"),
		field("note", mNote, required),
		field("recipient_user_ids", listOf(tUUID), "[]"),
		field("recipient_character_ids", listOf(tUUID), "[]"),
		field("tags", listOf(tStr), "[]"),
		field("read_by", listOf(tUUID), "[]"),
		field("read_at_by", pyMapOf{tTime}, "{}"),
		field("revoked_at", optOf(tTime), "null"),
		field("edited_at", optOf(tTime), "null"),
		field("edited_by", optOf(tUUID), "null"),
	}}

	mReply = &pyModel{[]pyField{
		field("id", tUUID, required),
		field("note_id", tUUID, required),
		field("author_id", tUUID, required),
		field("author_role", pyLiteral{"master", "player"}, required),
		field("author_name", optOf(tStr), "null"),
		field("text", tStr, required),
		field("created_at", tTime, required),
		field("edited_at", optOf(tTime), "null"),
		field("deleted_at", optOf(tTime), "null"),
	}}

	mMapOverlay = &pyModel{[]pyField{
		field("id", tUUID, required),
		field("location_id", tUUID, required),
		field("canvas_id", optOf(tUUID), "null"),
		field("name", tStr, `""`),
		field("scene", tDict, "{}"),
	}}

	mPresented = &pyModel{[]pyField{
		field("presentation_id", tUUID, required),
		field("scene_id", tUUID, required),
		field("entity_type", pyLiteral{"npc", "game_item", "player_character", "location"}, required),
		field("entity", tDict, required),
		field("data_access", pyLiteral{"none", "full"}, `"none"`),
	}}
)

func init() {
	itemFields := []pyField{
		field("name", tStr, required),
		field("tags", optOf(listOf(tStr)), "null"),
		field("description_for_master", optOf(tStr), "null"),
		field("description_for_players", optOf(tStr), "null"),
		field("icon_url", optOf(tURL), "null"),
		field("img_url", optOf(tURL), "null"),
		field("quest_html_mark", optOf(tStr), "null"),
		field("card_version", optOf(tStr), "null"),
		field("id", tUUID, required),
		field("source_entity_id", optOf(tUUID), "null"),
		field("copied_from", optOf(tUUID), "null"),
		field("data", tDict, "{}"),
		field("owned_items", listOf(mGameItemOut), "[]"),
	}
	mGameItemOut.fields = itemFields
	mContainerItemOut.fields = append(append([]pyField{}, itemFields...),
		field("qty", tInt, "1"), field("equipped", tBool, "false"))
	mItemContainerOut.fields = []pyField{
		field("id", tUUID, required),
		field("scenario_id", optOf(tUUID), "null"),
		field("name", tStr, `""`),
		field("data", tDict, "{}"),
		field("owner_type", optOf(tStr), "null"),
		field("owner_id", optOf(tUUID), "null"),
		field("open_to_players", tBool, "false"),
		field("is_default", tBool, "false"),
		field("sort_order", tInt, "0"),
		field("items", listOf(mContainerItemOut), "[]"),
	}
	mPlayerCharacter.fields = []pyField{
		field("name", tStr, required),
		field("short_desc", optOf(tStr), "null"),
		field("story", optOf(tStr), "null"),
		field("icon_url", optOf(tURL), "null"),
		field("img_url", optOf(tURL), "null"),
		field("tags", optOf(listOf(tStr)), "null"),
		field("location_id", optOf(tUUID), "null"),
		field("bound_user_id", optOf(tUUID), "null"),
		field("card_version", optOf(tStr), "null"),
		field("id", tUUID, required),
		field("application_id", optOf(tUUID), "null"),
		field("source_entity_id", optOf(tUUID), "null"),
		field("copied_from", optOf(tUUID), "null"),
		field("data", tDict, "{}"),
		field("owned_items", listOf(mGameItemOut), "[]"),
		field("containers", listOf(mItemContainerOut), "[]"),
	}
	mPlayerWithHero.fields = []pyField{
		field("game_session_id", optOf(tUUID), "null"),
		field("character_id", optOf(tUUID), "null"),
		field("name", tStr, required),
		field("id", tUUID, required),
		field("application_id", optOf(tUUID), "null"),
		field("joined_at", optOf(tTime), required), // умолчание — now()
		field("user", mUser, required),
		field("is_ready", optOf(tBool), "false"),
		field("is_active", tBool, "true"),
		field("color", optOf(tStr), `"#ffffff"`),
		field("icon_url", optOf(tURL), required),
		field("img_url", optOf(tURL), required),
		field("character", optOf(mPlayerCharacter), "null"),
	}
}

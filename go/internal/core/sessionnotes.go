package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Заметки за столом (note_manager.py): ответы на сообщения, отзыв и прочтение рассылки,
// статус заметки; показать, завести и править заметку — в sessionnotes_publish.go. Рассылки, ответы и уведомления лежат в документе Redis. Python пересобирает
// изменённую рассылку моделью целиком; Go правит в ней те же поля на месте, поэтому берётся
// только за тела, записанные моделью: ключи по порядку, uuid в каноническом виде. Остальное
// ведёт Python.

const (
	kindPlot     = "kind:plot"
	kindDispatch = "kind:dispatch"
	kindTask     = "kind:task"
)

// Ключи тел по порядку полей моделей.
var (
	dispatchKeys = []string{"id", "sent_at", "sender_id", "sender_role", "sender_name", "note",
		"recipient_user_ids", "recipient_character_ids", "tags", "read_by", "read_at_by", "revoked_at",
		"edited_at", "edited_by"}
	snapNoteKeys = []string{"name", "text", "allowed_character_shown_json", "icon_url", "img_url", "tags",
		"is_checked", "owner_user_id", "owner_role", "parent_note_id", "sort_order", "card_version", "id",
		"character_shown", "source_entity_id"}
	replyKeys     = []string{"id", "note_id", "author_id", "author_role", "author_name", "text", "created_at", "edited_at", "deleted_at"}
	noteShownKeys = []string{"id", "dt", "notif_type", "initiator_id", "recipients", "readed_by", "note"}
)

// dispatch — SessionDispatch: тело и то, что из него читают действия.
type dispatch struct {
	raw, note        ordered
	id, sender, noid uuid.UUID
	role             string
	recipients       []uuid.UUID
	chars            []uuid.UUID
	readBy           []uuid.UUID
	tags             []string
	revoked          bool
}

type reply struct {
	raw        ordered
	id, author uuid.UUID
}

// notesDoc — рассылки, ответы и уведомления стола; dirty — что записать обратно.
type notesDoc struct {
	dispatches    []dispatch
	replies       []reply
	notifications []json.RawMessage
	dirty         map[string]bool
}

func sameKeys(o ordered, keys []string) bool {
	if len(o) != len(keys) {
		return false
	}
	for i, p := range o {
		if p.key != keys[i] {
			return false
		}
	}
	return true
}

// canonID — uuid строкой в том виде, в каком его пишет pydantic.
func canonID(raw json.RawMessage) (uuid.UUID, bool) {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(s)
	return id, err == nil && id.String() == s
}

func canonIDs(raw json.RawMessage, nullable bool) ([]uuid.UUID, bool) {
	if nullable && isNull(raw) {
		return nil, true
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil || list == nil {
		return nil, false
	}
	out := make([]uuid.UUID, 0, len(list))
	for _, it := range list {
		id, ok := canonID(it)
		if !ok {
			return nil, false
		}
		out = append(out, id)
	}
	return out, true
}

func optTime(raw json.RawMessage) bool {
	if isNull(raw) {
		return true
	}
	var s string
	return json.Unmarshal(raw, &s) == nil
}

func optCanonID(raw json.RawMessage) bool {
	if isNull(raw) {
		return true
	}
	_, ok := canonID(raw)
	return ok
}

func readSnapNote(raw json.RawMessage) (ordered, uuid.UUID, bool) {
	text := string(raw)
	n := parseOrdered(&text)
	if !sameKeys(n, snapNoteKeys) {
		return nil, uuid.Nil, false
	}
	id, ok := canonID(n.get("id"))
	if !ok {
		return nil, uuid.Nil, false
	}
	if _, ok := canonIDs(n.get("character_shown"), true); !ok {
		return nil, uuid.Nil, false
	}
	if t := n.get("tags"); !isNull(t) {
		var tags []string
		if json.Unmarshal(t, &tags) != nil {
			return nil, uuid.Nil, false
		}
	}
	return n, id, true
}

func readDispatch(raw json.RawMessage) (dispatch, bool) {
	text := string(raw)
	o := parseOrdered(&text)
	if !sameKeys(o, dispatchKeys) {
		return dispatch{}, false
	}
	var d dispatch
	var ok1, ok2, ok3, ok4, ok5, ok6 bool
	d.raw = o
	d.id, ok1 = canonID(o.get("id"))
	d.sender, ok2 = canonID(o.get("sender_id"))
	d.recipients, ok3 = canonIDs(o.get("recipient_user_ids"), false)
	d.chars, ok4 = canonIDs(o.get("recipient_character_ids"), false)
	d.readBy, ok5 = canonIDs(o.get("read_by"), false)
	d.note, d.noid, ok6 = readSnapNote(o.get("note"))
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return dispatch{}, false
	}
	if json.Unmarshal(o.get("sender_role"), &d.role) != nil || d.role != "master" && d.role != "player" {
		return dispatch{}, false
	}
	if json.Unmarshal(o.get("tags"), &d.tags) != nil || d.tags == nil {
		return dispatch{}, false
	}
	var readAt map[string]string
	if json.Unmarshal(o.get("read_at_by"), &readAt) != nil || readAt == nil {
		return dispatch{}, false
	}
	if !optTime(o.get("revoked_at")) || !optTime(o.get("edited_at")) || !optCanonID(o.get("edited_by")) {
		return dispatch{}, false
	}
	d.revoked = !isNull(o.get("revoked_at"))
	return d, true
}

func readReply(raw json.RawMessage) (reply, bool) {
	text := string(raw)
	o := parseOrdered(&text)
	if !sameKeys(o, replyKeys) {
		return reply{}, false
	}
	id, ok1 := canonID(o.get("id"))
	author, ok2 := canonID(o.get("author_id"))
	_, ok3 := canonID(o.get("note_id"))
	if !ok1 || !ok2 || !ok3 {
		return reply{}, false
	}
	return reply{raw: o, id: id, author: author}, true
}

// loadNotesDoc читает рассылки, ответы и уведомления одним запросом. Уведомление рассылки
// (тот же id) должно быть телом NoteShownNotification: Python пересобирает его моделью.
func (s *Server) loadNotesDoc(ctx context.Context, w *liveWorld) (*notesDoc, error) {
	text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched),
		".dispatches", ".message_replies", ".notifications").Text()
	if errors.Is(err, redis.Nil) {
		return nil, errors.New("нет документа стола")
	}
	if err != nil {
		return nil, err
	}
	var parts map[string][]json.RawMessage
	if err := json.Unmarshal([]byte(text), &parts); err != nil {
		return nil, err
	}
	doc := &notesDoc{notifications: parts[".notifications"], dirty: map[string]bool{}}
	ids := map[uuid.UUID]bool{}
	for _, raw := range parts[".dispatches"] {
		d, ok := readDispatch(raw)
		if !ok {
			return nil, errors.New("рассылка в документе не по модели")
		}
		doc.dispatches = append(doc.dispatches, d)
		ids[d.id] = true
	}
	for _, raw := range parts[".message_replies"] {
		r, ok := readReply(raw)
		if !ok {
			return nil, errors.New("ответ в документе не по модели")
		}
		doc.replies = append(doc.replies, r)
	}
	for _, raw := range doc.notifications {
		text := string(raw)
		n := parseOrdered(&text)
		var idText string
		if n == nil || json.Unmarshal(n.get("id"), &idText) != nil {
			continue
		}
		id, ok := pyUUID(idText)
		if !ok || !ids[id] {
			continue
		}
		var kind string
		_ = json.Unmarshal(n.get("notif_type"), &kind)
		if !sameKeys(n, noteShownKeys) || kind != "note_shown" {
			return nil, errors.New("уведомление рассылки не по модели")
		}
	}
	return doc, nil
}

func (s *Server) saveNotesDoc(ctx context.Context, w *liveWorld, doc *notesDoc) error {
	key := sessionKey(w.session, w.launched)
	bodies := map[string]any{}
	if doc.dirty["dispatches"] {
		list := make([]ordered, 0, len(doc.dispatches))
		for _, d := range doc.dispatches {
			list = append(list, d.raw)
		}
		bodies[".dispatches"] = list
	}
	if doc.dirty["message_replies"] {
		list := make([]ordered, 0, len(doc.replies))
		for _, r := range doc.replies {
			list = append(list, r.raw)
		}
		bodies[".message_replies"] = list
	}
	if doc.dirty["notifications"] {
		bodies[".notifications"] = doc.notifications
	}
	if len(bodies) == 0 {
		return nil
	}
	_, err := s.Redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for _, path := range []string{".dispatches", ".message_replies", ".notifications"} {
			body, has := bodies[path]
			if !has {
				continue
			}
			text, err := json.Marshal(body)
			if err != nil {
				return err
			}
			p.Do(ctx, "JSON.SET", key, path, string(text))
		}
		return nil
	})
	return err
}

func jsonRaw(v any) json.RawMessage { out, _ := json.Marshal(v); return out }

// senderName — _sender_name: имя, иначе почта, иначе id.
func senderName(u User) string {
	if u.FullName != nil && *u.FullName != "" {
		return *u.FullName
	}
	if u.Email != nil && *u.Email != "" {
		return *u.Email
	}
	return u.ID.String()
}

// canSeeNote — _user_can_see_note: мастер видит всё, хозяин — свою заметку, остальные — по
// неотозванной рассылке, которую отправили они сами, им или всем.
func canSeeNote(w *liveWorld, doc *notesDoc, user uuid.UUID, note uuid.UUID, master bool) bool {
	if master {
		return true
	}
	if w.has("note", note) {
		owner := w.master
		if o := w.noteOwner[note]; o != nil {
			owner = *o
		}
		if owner == user {
			return true
		}
	}
	for _, d := range doc.dispatches {
		if d.noid != note || d.revoked {
			continue
		}
		if d.sender == user || len(d.recipients) == 0 || slices.Contains(d.recipients, user) {
			return true
		}
	}
	return false
}

// ensureKindTags — _ensure_kind_tags: у рассылки всегда есть вид — задание, послание игрока или сюжет.
func ensureKindTags(tags, noteTags []string, role string) []string {
	merged := []string{}
	for _, t := range append(slices.Clone(tags), noteTags...) {
		if !slices.Contains(merged, t) && pyStrip(t) != "" {
			merged = append(merged, t)
		}
	}
	switch {
	case slices.Contains(merged, "task") || slices.Contains(merged, kindTask):
		if !slices.Contains(merged, kindTask) {
			merged = append(merged, kindTask)
		}
	case role == "player":
		if !slices.Contains(merged, kindDispatch) {
			merged = append(merged, kindDispatch)
		}
	case !slices.Contains(merged, kindPlot) && !slices.Contains(merged, kindDispatch):
		merged = append(merged, kindPlot)
	}
	return merged
}

// resetDispatchNotifications — _reset_dispatch_notifications: уведомления рассылки снова
// непрочитанные и со свежей заметкой; если их нет — заводятся заново.
func resetDispatchNotifications(doc *notesDoc, d dispatch, now time.Time) error {
	found := false
	noteRaw, err := d.note.MarshalJSON()
	if err != nil {
		return err
	}
	for i, raw := range doc.notifications {
		text := string(raw)
		n := parseOrdered(&text)
		var idText string
		if n == nil || json.Unmarshal(n.get("id"), &idText) != nil {
			continue
		}
		if id, ok := pyUUID(idText); !ok || id != d.id {
			continue
		}
		found = true
		out, err := n.with("note", noteRaw).with("readed_by", json.RawMessage("[]")).with("dt", jsonRaw(pyTime(now))).MarshalJSON()
		if err != nil {
			return err
		}
		doc.notifications[i] = out
	}
	if !found {
		emitDispatchNotifications(doc, d, noteRaw)
	}
	doc.dirty["notifications"] = true
	return nil
}

// emitDispatchNotifications — _emit_dispatch_notifications: по уведомлению каждому получателю.
func emitDispatchNotifications(doc *notesDoc, d dispatch, noteRaw json.RawMessage) {
	for _, uid := range d.recipients {
		n := ordered{}.with("id", jsonRaw(d.id)).with("dt", d.raw.get("sent_at")).with("notif_type", jsonRaw("note_shown")).
			with("initiator_id", jsonRaw(d.sender)).with("recipients", jsonRaw([]uuid.UUID{uid})).
			with("readed_by", json.RawMessage("[]")).with("note", noteRaw)
		out, _ := n.MarshalJSON()
		doc.notifications = append(doc.notifications, out)
	}
}

// setNote кладёт изменённый снимок заметки обратно в рассылку.
func (d *dispatch) setNote(note ordered) error {
	raw, err := note.MarshalJSON()
	if err != nil {
		return err
	}
	d.note = note
	d.raw = d.raw.with("note", raw)
	return nil
}

// noteAction — разобранное действие над заметками; run правит документ, bool — успех.
type noteAction func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error)

func parseNoteAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" && role != "player" {
		return wsAction{}, false
	}
	var run noteAction
	fields := []string{}
	switch kind {
	case "add_message_reply":
		note, ok1 := reqUUID(b, "note_id")
		text, ok2 := reqStr(b, "text")
		if !ok1 || !ok2 {
			return wsAction{}, false
		}
		fields = []string{"message_replies"}
		run = func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error) {
			return addMessageReply(w, u, master, doc, note, text, time.Now())
		}
	case "edit_message_reply", "delete_message_reply":
		id, ok1 := reqUUID(b, "reply_id")
		text, ok2 := "", true
		if kind == "edit_message_reply" {
			text, ok2 = reqStr(b, "text")
		}
		if !ok1 || !ok2 {
			return wsAction{}, false
		}
		fields = []string{"message_replies"}
		del := kind == "delete_message_reply"
		run = func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error) {
			return changeMessageReply(u, doc, id, text, del, time.Now())
		}
	case "revoke_dispatch":
		if role != "master" {
			return wsAction{}, false
		}
		id, ok1 := reqUUID(b, "dispatch_id")
		if !ok1 {
			return wsAction{}, false
		}
		fields = []string{"dispatches"}
		run = func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error) {
			return revokeDispatch(u, doc, id, time.Now())
		}
	case "mark_dispatch_opened":
		id, ok1 := reqUUID(b, "dispatch_id")
		if !ok1 {
			return wsAction{}, false
		}
		fields = []string{"dispatches", "notifications"}
		run = func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error) {
			return s.markDispatchOpened(ctx, w, u, master, doc, id, time.Now())
		}
	case "change_note_status":
		note, ok1 := reqUUID(b, "note_id")
		options := []string{"pending", "completed"}
		if role == "player" {
			options = []string{"pending"}
		}
		status := b.Literal("status", options, true)
		if !ok1 {
			return wsAction{}, false
		}
		fields = []string{"notes", "dispatches"}
		run = func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error) {
			return s.changeNoteStatus(ctx, w, u, master, doc, note, status)
		}
	case "note_shown":
		note, ok1 := reqUUID(b, "note_id")
		chars, ok2 := listUUIDs(b, "characters_ids")
		include, ok3 := role == "player", true
		if role == "player" && b.Has("include_master") {
			v := b.LaxBool("include_master")
			include, ok3 = v != nil && *v, v != nil
		}
		if !ok1 || !ok2 || !ok3 {
			return wsAction{}, false
		}
		fields = []string{"dispatches", "notifications"}
		run = func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error) {
			if !w.has("note", note) {
				return false, nil
			}
			n, err := s.note(ctx, s.DB, w.scenario, note)
			if errors.Is(err, noteNotFound) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			return publishNote(w, u, master, doc, n, chars, include, time.Now())
		}
	case "note_create":
		in, ok1 := readNoteCreate(b.Raw("note"))
		if !ok1 {
			return wsAction{}, false
		}
		fields = []string{"notes"}
		run = func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error) {
			role := "master"
			if !master {
				// player_create_note: у послания игрока обязателен свой тег.
				tags := []string{}
				for _, t := range in.Tags {
					if pyStrip(t) != "" && !slices.Contains(tags, t) {
						tags = append(tags, t)
					}
				}
				if len(tags) == 0 {
					return false, nil
				}
				if !slices.Contains(tags, kindDispatch) {
					tags = append(tags, kindDispatch)
				}
				in.Tags, role = tags, "player"
			}
			_, err := inTx(ctx, s, func(tx pgx.Tx) (uuid.UUID, error) {
				return s.insertSessionNote(ctx, tx, w, in, u.ID, role)
			})
			return err == nil, err
		}
	case "edit_note", "edit_dispatch":
		key := "note_id"
		if kind == "edit_dispatch" {
			key = "dispatch_id"
		}
		id, ok1 := reqUUID(b, key)
		in, ok2 := readNoteCreate(b.Raw("note"))
		if !ok1 || !ok2 {
			return wsAction{}, false
		}
		fields = []string{"notes"}
		byDispatch := kind == "edit_dispatch"
		run = func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error) {
			note := id
			if byDispatch {
				i := findDispatch(doc, id)
				if i < 0 || doc.dispatches[i].revoked {
					return false, nil
				}
				note = doc.dispatches[i].noid
			}
			return s.editNote(ctx, w, u, doc, note, in, time.Now())
		}
	case "dispatch_note":
		if role != "player" {
			return wsAction{}, false
		}
		in, ok1 := readNoteCreate(b.Raw("note"))
		chars, ok2 := listUUIDs(b, "character_ids")
		include, ok3 := true, true
		if b.Has("include_master") {
			v := b.LaxBool("include_master")
			include, ok3 = v != nil && *v, v != nil
		}
		if !ok1 || !ok2 || !ok3 {
			return wsAction{}, false
		}
		fields = []string{"notes", "dispatches", "notifications"}
		run = func(ctx context.Context, s *Server, w *liveWorld, u User, master bool, doc *notesDoc) (bool, error) {
			return s.playerDispatchNote(ctx, w, u, doc, in, chars, include, time.Now())
		}
	default:
		return wsAction{}, false
	}
	if b.Err() != nil {
		return wsAction{}, false
	}
	extra := &[]string{}
	return wsAction{role: role, kind: kind, fields: fields, extra: extra,
		ready: func(ctx context.Context, s *Server, w *liveWorld) bool {
			_, err := s.loadNotesDoc(ctx, w)
			return err == nil
		},
		run: func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
			doc, err := s.loadNotesDoc(ctx, w)
			if err != nil {
				return false, err
			}
			ok, err := run(ctx, s, w, u, w.master == u.ID, doc)
			if err != nil || !ok {
				return false, err
			}
			for _, f := range []string{"dispatches", "notifications"} {
				if doc.dirty[f] && !slices.Contains(fields, f) {
					*extra = append(*extra, f)
				}
			}
			return true, s.saveNotesDoc(ctx, w, doc)
		}}, true
}

// addMessageReply — add_message_reply: ответ под заметкой; рассылки этой заметки снова
// непрочитанные для всех, кроме автора.
func addMessageReply(w *liveWorld, u User, master bool, doc *notesDoc, note uuid.UUID, text string, now time.Time) (bool, error) {
	content := pyStrip(text)
	if content == "" || !canSeeNote(w, doc, u.ID, note, master) {
		return false, nil
	}
	role := "player"
	if master {
		role = "master"
	}
	id := uuid.New()
	doc.replies = append(doc.replies, reply{id: id, author: u.ID, raw: ordered{}.with("id", jsonRaw(id)).
		with("note_id", jsonRaw(note)).with("author_id", jsonRaw(u.ID)).with("author_role", jsonRaw(role)).
		with("author_name", jsonRaw(senderName(u))).with("text", jsonRaw(content)).with("created_at", jsonRaw(pyTime(now))).
		with("edited_at", json.RawMessage("null")).with("deleted_at", json.RawMessage("null"))})
	doc.dirty["message_replies"] = true

	for i := range doc.dispatches {
		d := &doc.dispatches[i]
		if d.noid != note || d.revoked {
			continue
		}
		var readers []json.RawMessage
		_ = json.Unmarshal(d.raw.get("read_by"), &readers)
		kept, ids := []json.RawMessage{}, []uuid.UUID{}
		for k, r := range readers {
			if d.readBy[k] == u.ID {
				kept, ids = append(kept, r), append(ids, u.ID)
			}
		}
		d.readBy = ids
		d.raw = d.raw.with("read_by", jsonRaw(kept)).with("edited_at", jsonRaw(pyTime(now))).with("edited_by", jsonRaw(u.ID))
		if err := resetDispatchNotifications(doc, *d, now); err != nil {
			return false, err
		}
		doc.dirty["dispatches"] = true
	}
	return true, nil
}

// changeMessageReply — edit_message_reply и delete_message_reply: только свой ответ.
func changeMessageReply(u User, doc *notesDoc, id uuid.UUID, text string, del bool, now time.Time) (bool, error) {
	content := pyStrip(text)
	if !del && content == "" {
		return false, nil
	}
	found := false
	for i := range doc.replies {
		r := &doc.replies[i]
		if r.id != id {
			continue
		}
		if r.author != u.ID {
			return false, nil
		}
		if del {
			r.raw = r.raw.with("deleted_at", jsonRaw(pyTime(now)))
		} else {
			r.raw = r.raw.with("text", jsonRaw(content)).with("edited_at", jsonRaw(pyTime(now)))
		}
		found = true
	}
	if !found {
		return false, nil
	}
	doc.dirty["message_replies"] = true
	return true, nil
}

func findDispatch(doc *notesDoc, id uuid.UUID) int {
	return slices.IndexFunc(doc.dispatches, func(d dispatch) bool { return d.id == id })
}

// replaceDispatch — _replace_dispatch: тело кладётся на место всех рассылок с этим id.
func replaceDispatch(doc *notesDoc, d dispatch) {
	for i := range doc.dispatches {
		if doc.dispatches[i].id == d.id {
			doc.dispatches[i] = d
		}
	}
	doc.dirty["dispatches"] = true
}

// revokeDispatch — revoke_dispatch: отозвать может только отправитель.
func revokeDispatch(u User, doc *notesDoc, id uuid.UUID, now time.Time) (bool, error) {
	i := findDispatch(doc, id)
	if i < 0 || doc.dispatches[i].revoked || doc.dispatches[i].sender != u.ID {
		return false, nil
	}
	d := doc.dispatches[i]
	d.raw = d.raw.with("revoked_at", jsonRaw(pyTime(now)))
	d.revoked = true
	replaceDispatch(doc, d)
	return true, nil
}

// markDispatchOpened — mark_dispatch_opened: отметка о прочтении, прочитанное уведомление, а
// персонаж игрока-получателя попадает в character_shown снимков этой заметки.
func (s *Server) markDispatchOpened(ctx context.Context, w *liveWorld, u User, master bool, doc *notesDoc, id uuid.UUID, now time.Time) (bool, error) {
	i := findDispatch(doc, id)
	if i < 0 || doc.dispatches[i].revoked {
		return false, nil
	}
	d := doc.dispatches[i]
	allowed := len(d.recipients) == 0 || slices.Contains(d.recipients, u.ID) || d.sender == u.ID
	if !allowed && !master {
		return false, nil
	}
	if !slices.Contains(d.readBy, u.ID) {
		var readers []json.RawMessage
		_ = json.Unmarshal(d.raw.get("read_by"), &readers)
		readers = append(readers, jsonRaw(u.ID))
		at := string(d.raw.get("read_at_by"))
		times := parseOrdered(&at).with(u.ID.String(), jsonRaw(pyTime(now)))
		atRaw, err := times.MarshalJSON()
		if err != nil {
			return false, err
		}
		d.readBy = append(slices.Clone(d.readBy), u.ID)
		d.raw = d.raw.with("read_by", jsonRaw(readers)).with("read_at_by", atRaw)
	}
	replaceDispatch(doc, d)

	if len(d.chars) > 0 && !master {
		var char *uuid.UUID
		for _, p := range w.players {
			if p.user != nil && *p.user == u.ID && p.characterID != nil {
				char = p.characterID
				break
			}
		}
		if char != nil && slices.Contains(d.chars, *char) {
			if err := appendCharacterShown(doc, d.noid, *char); err != nil {
				return false, err
			}
		}
	}
	if err := s.saveNotesDoc(ctx, w, doc); err != nil {
		return false, err
	}
	doc.dirty = map[string]bool{}
	if _, err := s.readNotifications(ctx, w, u.ID, []uuid.UUID{id}); err != nil {
		return false, err
	}
	return true, nil
}

// appendCharacterShown — _append_character_shown: персонаж в character_shown всех снимков заметки.
func appendCharacterShown(doc *notesDoc, note uuid.UUID, char uuid.UUID) error {
	for i := range doc.dispatches {
		d := &doc.dispatches[i]
		if d.noid != note {
			continue
		}
		shown, _ := canonIDs(d.note.get("character_shown"), true)
		var raws []json.RawMessage
		if v := d.note.get("character_shown"); !isNull(v) {
			_ = json.Unmarshal(v, &raws)
		}
		if raws == nil {
			raws = []json.RawMessage{}
		}
		if !slices.Contains(shown, char) {
			raws = append(raws, jsonRaw(char))
		}
		if err := d.setNote(d.note.with("character_shown", jsonRaw(raws))); err != nil {
			return err
		}
		doc.dirty["dispatches"] = true
	}
	return nil
}

// changeNoteStatus — change_note_status: метка pending или completed в тегах заметки, теги
// снимков в рассылках вслед за ней.
func (s *Server) changeNoteStatus(ctx context.Context, w *liveWorld, u User, master bool, doc *notesDoc, note uuid.UUID, status *string) (bool, error) {
	if !w.has("note", note) || !canSeeNote(w, doc, u.ID, note, master) {
		return false, nil
	}
	tags, err := inTx(ctx, s, func(tx pgx.Tx) ([]string, error) {
		var raw *string
		err := tx.QueryRow(ctx, `SELECT tags::text FROM note WHERE id = $1 AND scenario_id = $2 FOR UPDATE`,
			note, w.scenario).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		before, err := jsonTags(raw)
		if err != nil {
			return nil, err
		}
		tags := slices.Clone(before)
		if tags == nil {
			tags = []string{}
		}
		drop := func(t string) {
			if i := slices.Index(tags, t); i >= 0 {
				tags = slices.Delete(tags, i, i+1)
			}
		}
		switch {
		case status != nil && *status == "pending":
			if !slices.Contains(tags, "pending") {
				tags = append(tags, "pending")
			}
			drop("completed")
		case status != nil && *status == "completed":
			if !slices.Contains(tags, "completed") {
				tags = append(tags, "completed")
			}
			drop("pending")
		default:
			kept := []string{}
			for _, t := range tags {
				if t != "pending" && t != "completed" {
					kept = append(kept, t)
				}
			}
			tags = kept
		}
		if !slices.Equal(tags, before) || raw == nil || *raw == "null" {
			if _, err := tx.Exec(ctx, `UPDATE note SET tags = $2::text::json WHERE id = $1`, note, string(jsonRaw(tags))); err != nil {
				return nil, err
			}
		}
		return tags, nil
	})
	if err != nil || tags == nil {
		return false, err
	}
	for i := range doc.dispatches {
		d := &doc.dispatches[i]
		if d.noid != note {
			continue
		}
		if err := d.setNote(d.note.with("tags", jsonRaw(tags))); err != nil {
			return false, err
		}
		d.tags = ensureKindTags(d.tags, tags, d.role)
		d.raw = d.raw.with("tags", jsonRaw(d.tags))
		doc.dirty["dispatches"] = true
	}
	return true, nil
}

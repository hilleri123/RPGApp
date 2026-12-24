package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Заметки за столом, часть 2: показать заметку (рассылка), завести, править, послание игрока.
// Снимок заметки в рассылке — InnerNote из строки базы: тот же вид, что noteOut.

// readNoteCreate — NoteCreate из сообщения. Родителя Go не берёт: Python его не проверяет, и
// чужой или несуществующий родитель роняет ему запись — пусть так и отвечает он.
func readNoteCreate(raw json.RawMessage) (noteOut, bool) {
	if raw == nil {
		return noteOut{}, false
	}
	b, err := parseBody(raw)
	if err != nil {
		return noteOut{}, false
	}
	in := readNoteFields(b)
	if b.Err() != nil {
		return noteOut{}, false
	}
	return in.n, true
}

// insertSessionNote — notes_service.create_note за столом: хозяин — тот, кто завёл, теги игры
// из лобби добавляет хук, рабочих тегов у сокета нет.
func (s *Server) insertSessionNote(ctx context.Context, tx pgx.Tx, w *liveWorld, n noteOut, owner uuid.UUID, role string) (uuid.UUID, error) {
	tags, err := GameTags(ctx, tx, w.scenario, n.Tags)
	if err != nil {
		return uuid.Nil, err
	}
	id := uuid.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO note (id, scenario_id, name, text, allowed_character_shown_json, icon_url, img_url, tags,
			owner_user_id, owner_role, parent_note_id, sort_order)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		id, w.scenario, n.Name, n.Text, jsonOrNull(n.AllowedCharacterShownJSON), n.IconURL, n.ImgURL,
		jsonOrNull(tags), owner, role, n.ParentNoteID, n.SortOrder)
	return id, err
}

// noteOwnerOf — _note_owner_id: хозяин заметки, без него — мастер.
func noteOwnerOf(n noteOut, w *liveWorld) uuid.UUID {
	if n.OwnerUserID != nil {
		return *n.OwnerUserID
	}
	return w.master
}

// recipientsOf — _resolve_recipient_users: мастер (если просили), потом игроки за этими персонажами.
func recipientsOf(w *liveWorld, chars []uuid.UUID, includeMaster bool) []uuid.UUID {
	out := []uuid.UUID{}
	if includeMaster {
		out = append(out, w.master)
	}
	for _, p := range w.players {
		if p.characterID == nil || p.user == nil || !slices.Contains(chars, *p.characterID) || slices.Contains(out, *p.user) {
			continue
		}
		out = append(out, *p.user)
	}
	return out
}

// snapNote — снимок заметки для рассылки с данным character_shown.
func snapNote(n noteOut, shown json.RawMessage) (ordered, error) {
	n.CardVersion, n.CharacterShown = nil, nil
	raw, err := json.Marshal(n)
	if err != nil {
		return nil, err
	}
	text := string(raw)
	return parseOrdered(&text).with("character_shown", shown), nil
}

// publishNote — publish_note: рассылка заметки её хозяином, уведомления получателям.
func publishNote(w *liveWorld, u User, master bool, doc *notesDoc, note noteOut, chars []uuid.UUID, includeMaster bool, now time.Time) (bool, error) {
	if noteOwnerOf(note, w) != u.ID {
		return false, nil
	}
	recipients := recipientsOf(w, chars, includeMaster)
	if len(recipients) == 0 {
		return false, nil
	}
	role := "player"
	if master {
		role = "master"
	}
	shown := []uuid.UUID{}
	for _, c := range chars {
		if !slices.Contains(shown, c) {
			shown = append(shown, c)
		}
	}
	snap, err := snapNote(note, jsonRaw(shown))
	if err != nil {
		return false, err
	}
	snapRaw, _ := snap.MarshalJSON()
	if chars == nil {
		chars = []uuid.UUID{}
	}
	id := uuid.New()
	tags := ensureKindTags(note.Tags, note.Tags, role)
	d := dispatch{id: id, sender: u.ID, noid: note.ID, role: role, recipients: recipients, chars: chars,
		readBy: []uuid.UUID{}, tags: tags, note: snap,
		raw: ordered{}.with("id", jsonRaw(id)).with("sent_at", jsonRaw(pyTime(now))).with("sender_id", jsonRaw(u.ID)).
			with("sender_role", jsonRaw(role)).with("sender_name", jsonRaw(senderName(u))).with("note", snapRaw).
			with("recipient_user_ids", jsonRaw(recipients)).with("recipient_character_ids", jsonRaw(chars)).
			with("tags", jsonRaw(tags)).with("read_by", json.RawMessage("[]")).with("read_at_by", json.RawMessage("{}")).
			with("revoked_at", json.RawMessage("null")).with("edited_at", json.RawMessage("null")).
			with("edited_by", json.RawMessage("null"))}
	doc.dispatches = append(doc.dispatches, d)
	doc.dirty["dispatches"] = true
	for _, c := range chars {
		if err := appendCharacterShown(doc, note.ID, c); err != nil {
			return false, err
		}
	}
	emitDispatchNotifications(doc, d, snapRaw)
	doc.dirty["notifications"] = true
	return true, nil
}

// noteFingerprint — _note_content_fingerprint: то, что игрок видит в рассылке.
type noteFingerprint struct {
	name            string
	text, icon, img *string
	tags, allowed   []string
}

func fingerprintOf(name string, text, icon, img *string, tags []string, allowed []uuid.UUID) noteFingerprint {
	f := noteFingerprint{name: name, text: text, icon: icon, img: img, tags: slices.Clone(tags)}
	for _, a := range allowed {
		f.allowed = append(f.allowed, a.String())
	}
	sort.Strings(f.tags)
	sort.Strings(f.allowed)
	return f
}

func sameFingerprint(a, b noteFingerprint) bool {
	eq := func(x, y *string) bool { return x == nil && y == nil || x != nil && y != nil && *x == *y }
	return a.name == b.name && eq(a.text, b.text) && eq(a.icon, b.icon) && eq(a.img, b.img) &&
		slices.Equal(a.tags, b.tags) && slices.Equal(a.allowed, b.allowed)
}

func snapFingerprint(n ordered) (noteFingerprint, bool) {
	var v struct {
		Name    string      `json:"name"`
		Text    *string     `json:"text"`
		Icon    *string     `json:"icon_url"`
		Img     *string     `json:"img_url"`
		Tags    []string    `json:"tags"`
		Allowed []uuid.UUID `json:"allowed_character_shown_json"`
	}
	raw, err := n.MarshalJSON()
	if err != nil || json.Unmarshal(raw, &v) != nil {
		return noteFingerprint{}, false
	}
	return fingerprintOf(v.Name, v.Text, v.Icon, v.Img, v.Tags, v.Allowed), true
}

// syncDispatchesAfterEdit — sync_dispatches_after_notes_change: снимки, разошедшиеся с базой,
// получают свежую заметку, рассылка снова непрочитанная.
func (s *Server) syncDispatchesAfterEdit(ctx context.Context, w *liveWorld, doc *notesDoc, editor *uuid.UUID, now time.Time) error {
	ids := []uuid.UUID{}
	for _, d := range doc.dispatches {
		if !d.revoked && !slices.Contains(ids, d.noid) {
			ids = append(ids, d.noid)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.DB.Query(ctx, `SELECT `+noteColumns+` FROM note WHERE scenario_id = $1 AND id = ANY($2)`, w.scenario, ids)
	if err != nil {
		return err
	}
	fresh := map[uuid.UUID]noteOut{}
	for rows.Next() {
		n, err := scanNote(rows)
		if err != nil {
			rows.Close()
			return err
		}
		fresh[n.ID] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range doc.dispatches {
		d := &doc.dispatches[i]
		n, ok := fresh[d.noid]
		if d.revoked || !ok {
			continue
		}
		have, okF := snapFingerprint(d.note)
		if !okF {
			return errors.New("снимок заметки не разобран")
		}
		if sameFingerprint(have, fingerprintOf(n.Name, n.Text, n.IconURL, n.ImgURL, n.Tags, n.AllowedCharacterShownJSON)) {
			continue
		}
		snap, err := snapNote(n, d.note.get("character_shown"))
		if err != nil {
			return err
		}
		if err := d.setNote(snap); err != nil {
			return err
		}
		d.tags = ensureKindTags(d.tags, n.Tags, d.role)
		d.readBy = []uuid.UUID{}
		d.raw = d.raw.with("tags", jsonRaw(d.tags)).with("read_by", json.RawMessage("[]")).
			with("read_at_by", json.RawMessage("{}"))
		if editor != nil {
			d.raw = d.raw.with("edited_at", jsonRaw(pyTime(now))).with("edited_by", jsonRaw(*editor))
		}
		if err := resetDispatchNotifications(doc, *d, now); err != nil {
			return err
		}
		doc.dirty["dispatches"] = true
	}
	return nil
}

// editNote — edit_note: хозяин правит заметку целиком (update_note: всё, кроме хозяина и
// is_checked, берётся из присланного, недостающее — по умолчанию).
func (s *Server) editNote(ctx context.Context, w *liveWorld, u User, doc *notesDoc, id uuid.UUID, in noteOut, now time.Time) (bool, error) {
	if !w.has("note", id) {
		return false, nil
	}
	owner := w.master
	if o := w.noteOwner[id]; o != nil {
		owner = *o
	}
	if owner != u.ID {
		return false, nil
	}
	tag, err := s.DB.Exec(ctx, `
		UPDATE note SET name = $2, text = $3, allowed_character_shown_json = $4, icon_url = $5, img_url = $6,
			tags = $7, parent_note_id = $9, sort_order = $8
		WHERE id = $1`,
		id, in.Name, in.Text, jsonOrNull(in.AllowedCharacterShownJSON), in.IconURL, in.ImgURL, jsonOrNull(in.Tags), in.SortOrder,
		in.ParentNoteID)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	return true, s.syncDispatchesAfterEdit(ctx, w, doc, &u.ID, now)
}

// playerDispatchNote — player_dispatch_note: игрок заводит послание и сразу рассылает его.
// Python заводил заметку и тогда, когда разослать было некому, и отвечал отказом; Go
// сначала проверяет получателей и без них ничего не пишет.
func (s *Server) playerDispatchNote(ctx context.Context, w *liveWorld, u User, doc *notesDoc, in noteOut, chars []uuid.UUID, include bool, now time.Time) (bool, error) {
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
	in.Tags = tags
	chars = slices.Clone(chars)
	for _, c := range in.AllowedCharacterShownJSON {
		if !slices.Contains(chars, c) {
			chars = append(chars, c)
		}
	}
	if len(recipientsOf(w, chars, include)) == 0 {
		return false, nil
	}
	note, err := inTx(ctx, s, func(tx pgx.Tx) (noteOut, error) {
		id, err := s.insertSessionNote(ctx, tx, w, in, u.ID, "player")
		if err != nil {
			return noteOut{}, err
		}
		return s.note(ctx, tx, w.scenario, id)
	})
	if err != nil {
		return false, err
	}
	return publishNote(w, u, false, doc, note, chars, include, now)
}

// listUUIDs — List[UUID] с умолчанием: нет поля — пусто, null — ошибка.
func listUUIDs(b *Body, name string) ([]uuid.UUID, bool) {
	if b.Has(name) && b.Raw(name) == nil {
		return nil, false
	}
	v := b.UUIDs(name)
	if v == nil {
		v = []uuid.UUID{}
	}
	return v, b.Err() == nil
}

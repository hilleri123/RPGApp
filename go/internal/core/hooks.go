package core

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// То, что ядро на Python делает при каждой записи в базу хуками SQLAlchemy
// (scenario_edited.py, session_tags.py, work_tags.py). Go зовёт это из каждой ручки сам.

// TouchEdited — отметка последней правки заготовки: по ней список сценариев ставит свежие наверх.
// Запущенные копии не отмечаются; чаще раза в минуту строку сценария не трогаем.
func TouchEdited(ctx context.Context, tx pgx.Tx, scenarios ...uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE scenario SET edited_at = now()
		WHERE id = ANY($1) AND NOT coalesce(is_session_snapshot, false) AND source_scenario_id IS NULL
		  AND (edited_at IS NULL OR edited_at < now() - interval '1 minute')`, scenarios)
	return err
}

// NewTags — теги нового объекта сценария: свои, плюс теги игры, выбранные в лобби, плюс рабочие
// теги мастера из заголовка X-Work-Tags. Уже существующий объект их не получает.
func NewTags(ctx context.Context, tx pgx.Tx, r *http.Request, scenario uuid.UUID, tags []string) ([]string, error) {
	tags, err := GameTags(ctx, tx, scenario, tags)
	if err != nil {
		return nil, err
	}
	work := workTags(r.Header.Get("X-Work-Tags"), scenario)
	if len(work) > 0 {
		var known []string
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(key), '{}') FROM scenario_tag
			WHERE scenario_id = $1 AND key = ANY($2)`, scenario, work).Scan(&known); err != nil {
			return nil, err
		}
		var keep []string
		for _, k := range work {
			if slices.Contains(known, k) {
				keep = append(keep, k)
			}
		}
		tags = withTags(tags, keep)
	}
	return tags, nil
}

// GameTags — теги игры, выбранные в лобби идущих игр этого сценария (session_tags.py). Их
// получает всё новое, в том числе заведённое из сокета стола, где рабочих тегов нет.
func GameTags(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, tags []string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT default_tags FROM game_session
		WHERE scenario_id = $1 AND is_active AND default_tags IS NOT NULL`, scenario)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var extra []string
		if err := rows.Scan(&extra); err != nil {
			rows.Close()
			return nil, err
		}
		tags = withTags(tags, extra)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tags, nil
}

// withTags дописывает теги без повторов. Пустое добавление оставляет nil как есть.
func withTags(tags, extra []string) []string {
	if len(extra) == 0 {
		return tags
	}
	out := slices.Clone(tags)
	for _, t := range extra {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out
}

// workTags разбирает `<id сценария> <ключ>,<ключ>`; ключи закодированы как в URL.
func workTags(raw string, scenario uuid.UUID) []string {
	head, rest, _ := strings.Cut(strings.TrimSpace(raw), " ")
	id, err := uuid.Parse(head)
	if err != nil || id != scenario {
		return nil
	}
	var keys []string
	for _, k := range strings.Split(rest, ",") {
		k, err := url.PathUnescape(strings.TrimSpace(k))
		k = strings.TrimSpace(k)
		if err == nil && k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// Объекты, которые могут входить во фронт (FRONT_ENTITY у Python).
const (
	FrontNPC       = "npc"
	FrontStoryBeat = "story_beat"
	FrontItem      = "item"
	FrontCounter   = "counter"
	FrontLocation  = "location"
)

// FrontTags — тег фронта и участие во фронте одно и то же: поставили тег — объект вошёл
// во фронт, сняли — вышел. before — теги до записи (nil у нового объекта), after — после.
func FrontTags(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, kind string, id uuid.UUID, before, after []string) error {
	var added, removed []string
	for _, t := range after {
		if !slices.Contains(before, t) && !slices.Contains(added, t) {
			added = append(added, t)
		}
	}
	for _, t := range before {
		if !slices.Contains(after, t) && !slices.Contains(removed, t) {
			removed = append(removed, t)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return nil
	}
	if len(added) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO front_member (id, front_id, entity_type, entity_id)
			SELECT gen_random_uuid(), front_id, $3, $4 FROM scenario_tag
			WHERE scenario_id = $1 AND kind = 'front' AND front_id IS NOT NULL AND key = ANY($2)
			ON CONFLICT (front_id, entity_type, entity_id) DO NOTHING`, scenario, added, kind, id); err != nil {
			return err
		}
	}
	if len(removed) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM front_member WHERE entity_type = $3 AND entity_id = $4 AND front_id IN (
				SELECT front_id FROM scenario_tag
				WHERE scenario_id = $1 AND kind = 'front' AND front_id IS NOT NULL AND key = ANY($2))`,
			scenario, removed, kind, id); err != nil {
			return err
		}
	}
	return nil
}

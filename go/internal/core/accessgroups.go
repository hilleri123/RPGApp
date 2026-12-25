package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Группы доступа — app/routes/access_groups: группы мастеров, их участники и права групп на сценарии.
// Удаление группы остаётся у Python: там его делает ORM со своими каскадами.

var (
	groupNotFound  = failure{status: http.StatusNotFound, detail: "Группа не найдена"}
	groupNameTaken = failure{status: http.StatusConflict, detail: "Группа с таким именем уже существует"}
	notInGroup     = failure{status: http.StatusNotFound, detail: "Пользователь не найден в группе"}
	roleLevels     = []string{PermNone, PermRead, PermEditPartial, PermEditFull, PermAll}
)

func (s *Server) accessGroupRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /access_groups", s.listGroups)
	mux.HandleFunc("GET /access_groups/{$}", s.listGroups)
	mux.HandleFunc("POST /access_groups", s.createGroup)
	mux.HandleFunc("POST /access_groups/{$}", s.createGroup)
	mux.HandleFunc("GET /access_groups/{group_id}", s.getGroup)
	mux.HandleFunc("PATCH /access_groups/{group_id}", s.renameGroup)
	mux.HandleFunc("POST /access_groups/add_user", s.addGroupUser)
	mux.HandleFunc("GET /access_groups/{group_id}/member_levels", s.memberLevels)
	mux.HandleFunc("POST /access_groups/set_user_permission", s.setMemberLevel)
	mux.HandleFunc("POST /access_groups/remove_user", s.removeGroupUser)
	mux.HandleFunc("GET /access_groups/{group_id}/scenarios", s.groupScenarios)
	mux.HandleFunc("GET /access_groups/scenarios/{scenario_id}/groups", s.scenarioGroups)
	mux.HandleFunc("POST /access_groups/scenarios/{scenario_id}/groups", s.setScenarioGroup)
	mux.HandleFunc("DELETE /access_groups/scenarios/{scenario_id}/groups/{group_id}", s.dropScenarioGroup)
	mux.HandleFunc("GET /access_groups/scenarios/{scenario_id}/max_perm", s.maxPerm)
}

// groupUsers — участники группы, как selectinload(MasterGroup.users).
func (s *Server) groupUsers(ctx context.Context, group uuid.UUID) ([]userOut, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+userColumns+` FROM "user"
		JOIN user_master_group m ON m.user_id = "user".id WHERE m.master_group_id = $1`, group)
	if err != nil {
		return nil, err
	}
	users, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (userOut, error) {
		u, err := scanUser(r)
		return u.out(), err
	})
	return orEmpty(users), err
}

func (s *Server) groupsWithUsers(ctx context.Context, where string, args ...any) ([]masterGroupOut, error) {
	rows, err := s.DB.Query(ctx, `SELECT g.id, g.name FROM master_group g `+where, args...)
	if err != nil {
		return nil, err
	}
	groups, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (masterGroupOut, error) {
		var g masterGroupOut
		return g, r.Scan(&g.ID, &g.Name)
	})
	if err != nil {
		return nil, err
	}
	for i := range groups {
		if groups[i].Users, err = s.groupUsers(ctx, groups[i].ID); err != nil {
			return nil, err
		}
	}
	return orEmpty(groups), nil
}

func (s *Server) group(ctx context.Context, id uuid.UUID) (masterGroupOut, error) {
	list, err := s.groupsWithUsers(ctx, `WHERE g.id = $1`, id)
	if err == nil && len(list) == 0 {
		err = groupNotFound
	}
	if err != nil {
		return masterGroupOut{}, err
	}
	return list[0], nil
}

func (s *Server) listGroups(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.groupsWithUsers(r.Context(), "")
	s.answer(w, r, out, err)
}

func (s *Server) getGroup(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "group_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	g, err := s.group(r.Context(), id)
	s.answer(w, r, g, err)
}

// groupName — MasterGroupCreate: одно обязательное поле name.
func groupName(r *http.Request) (string, error) {
	b, err := ReadBody(r)
	if err != nil {
		return "", err
	}
	b.Required("name")
	name := b.Str("name", false)
	if err := b.Err(); err != nil {
		return "", err
	}
	return *name, nil
}

func uniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

func (s *Server) createGroup(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	name, err := groupName(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id := uuid.New()
	tag, err := s.DB.Exec(ctx, `INSERT INTO master_group (id, name) SELECT $1, $2::text
		WHERE NOT EXISTS (SELECT 1 FROM master_group WHERE name = $2)`, id, name)
	if uniqueViolation(err) || (err == nil && tag.RowsAffected() == 0) {
		err = groupNameTaken
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, masterGroupOut{ID: id, Name: name, Users: []userOut{}}, nil)
}

func (s *Server) renameGroup(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "group_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	name, err := groupName(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	var current string
	if err := s.DB.QueryRow(ctx, `SELECT name FROM master_group WHERE id = $1`, id).Scan(&current); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			err = groupNotFound
		}
		s.answer(w, r, nil, err)
		return
	}
	if name != current {
		var taken bool
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM master_group WHERE name = $1 AND id <> $2)`,
			name, id).Scan(&taken); err != nil || taken {
			if err == nil {
				err = groupNameTaken
			}
			s.answer(w, r, nil, err)
			return
		}
	}
	if _, err := s.DB.Exec(ctx, `UPDATE master_group SET name = $2 WHERE id = $1`, id, name); err != nil {
		if uniqueViolation(err) {
			err = groupNameTaken
		}
		s.answer(w, r, nil, err)
		return
	}
	g, err := s.group(ctx, id)
	s.answer(w, r, g, err)
}

// memberBody — MasterGroupAddUser: user_id, group_id и необязательный уровень.
func memberBody(r *http.Request) (user, group uuid.UUID, level *string, err error) {
	b, err := ReadBody(r)
	if err != nil {
		return
	}
	b.Required("user_id")
	b.Required("group_id")
	u, g := b.UUID("user_id"), b.UUID("group_id")
	level = b.Str("permission", true)
	for _, f := range []string{"user_id", "group_id"} {
		if b.Has(f) && isNull(b.fields[f]) {
			b.bad(f, "uuid_type", "UUID input should be a string, bytes or UUID object")
		}
	}
	if err = b.Err(); err != nil {
		return
	}
	return *u, *g, level, nil
}

func badLevel(level string) error {
	return failure{status: http.StatusBadRequest, detail: "Недопустимый уровень прав: " + level}
}

func (s *Server) addGroupUser(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	user, group, level, err := memberBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	var exists bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM "user" WHERE id = $1)`, user).Scan(&exists); err != nil || !exists {
		if err == nil {
			err = userNotFound
		}
		s.answer(w, r, nil, err)
		return
	}
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM master_group WHERE id = $1)`, group).Scan(&exists); err != nil || !exists {
		if err == nil {
			err = groupNotFound
		}
		s.answer(w, r, nil, err)
		return
	}
	already := failure{status: http.StatusConflict, detail: "Пользователь уже состоит в этой группе"}
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_master_group WHERE user_id = $1 AND master_group_id = $2)`,
		user, group).Scan(&exists); err != nil || exists {
		if err == nil {
			err = already
		}
		s.answer(w, r, nil, err)
		return
	}
	permission := PermAll
	if level != nil && *level != "" {
		permission = *level
	}
	if !slices.Contains(roleLevels, permission) {
		s.answer(w, r, nil, badLevel(permission))
		return
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO user_master_group (user_id, master_group_id, permission) VALUES ($1, $2, $3)`,
		user, group, permission); err != nil {
		if uniqueViolation(err) {
			err = already
		}
		s.answer(w, r, nil, err)
		return
	}
	g, err := s.group(ctx, group)
	s.answer(w, r, g, err)
}

func (s *Server) memberLevels(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "group_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT user_id, permission FROM user_master_group WHERE master_group_id = $1`, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out := map[string]string{}
	var user uuid.UUID
	var level string
	_, err = pgx.ForEachRow(rows, []any{&user, &level}, func() error {
		out[user.String()] = level
		return nil
	})
	s.answer(w, r, out, err)
}

func (s *Server) setMemberLevel(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	user, group, level, err := memberBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	permission := ""
	if level != nil {
		permission = *level
	}
	if !slices.Contains(roleLevels, permission) {
		s.answer(w, r, nil, badLevel(permission))
		return
	}
	tag, err := s.DB.Exec(r.Context(), `UPDATE user_master_group SET permission = $3 WHERE user_id = $1 AND master_group_id = $2`,
		user, group, permission)
	if err == nil && tag.RowsAffected() == 0 {
		err = notInGroup
	}
	s.answer(w, r, map[string]string{"user_id": user.String(), "permission": permission}, err)
}

func (s *Server) removeGroupUser(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	user, group, _, err := memberBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	tag, err := s.DB.Exec(r.Context(), `DELETE FROM user_master_group WHERE user_id = $1 AND master_group_id = $2`, user, group)
	if err == nil && tag.RowsAffected() == 0 {
		err = notInGroup
	}
	s.answer(w, r, map[string]string{"message": "Пользователь удален из группы"}, err)
}

// ── права групп на сценарий ───────────────────────────────────────────────────

type groupAccessOut struct {
	MasterGroupID uuid.UUID       `json:"master_group_id"`
	ScenarioID    uuid.UUID       `json:"scenario_id"`
	Permission    string          `json:"permission"`
	MasterGroup   *masterGroupOut `json:"master_group"`
	ScenarioName  *string         `json:"scenario_name"`
}

func (s *Server) groupScenarios(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "group_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	var exists bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM master_group WHERE id = $1)`, id).Scan(&exists); err != nil || !exists {
		if err == nil {
			err = groupNotFound
		}
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(ctx, `SELECT s.id, a.permission, s.name FROM master_group_scenario_access a
		JOIN scenario s ON s.id = a.scenario_id WHERE a.master_group_id = $1 AND s.is_session_snapshot = false
		ORDER BY s.name`, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (groupAccessOut, error) {
		o := groupAccessOut{MasterGroupID: id}
		var name string
		err := r.Scan(&o.ScenarioID, &o.Permission, &name)
		o.ScenarioName = &name
		return o, err
	})
	s.answer(w, r, orEmpty(out), err)
}

// sharing — раздавать доступ к сценарию может тот, у кого на него все права.
func (s *Server) sharing(ctx context.Context, u User, id uuid.UUID) error {
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		return err
	}
	perm, err := s.permission(ctx, s.DB, u, sc)
	if err == nil && !atLeast(perm, PermAll) {
		err = failure{status: http.StatusForbidden, detail: "Управлять доступом к сценарию может только его владелец"}
	}
	return err
}

// sharingPath — мастер и id сценария из пути; права проверяются после разбора запроса, как у FastAPI.
func (s *Server) sharingPath(w http.ResponseWriter, r *http.Request) (User, uuid.UUID, error) {
	u, err := s.master(w, r)
	if err != nil {
		return u, uuid.Nil, err
	}
	id, err := PathID(r, "scenario_id")
	return u, id, err
}

func (s *Server) scenarioGroups(w http.ResponseWriter, r *http.Request) {
	u, id, err := s.sharingPath(w, r)
	if err == nil {
		err = s.sharing(r.Context(), u, id)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	rows, err := s.DB.Query(ctx, `SELECT g.id, g.name, a.permission FROM master_group g
		LEFT JOIN master_group_scenario_access a ON a.master_group_id = g.id AND a.scenario_id = $1
		ORDER BY g.name`, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (groupAccessOut, error) {
		o := groupAccessOut{ScenarioID: id, MasterGroup: &masterGroupOut{}}
		var perm *string
		err := r.Scan(&o.MasterGroupID, &o.MasterGroup.Name, &perm)
		o.MasterGroup.ID = o.MasterGroupID
		o.Permission = PermNone
		if perm != nil && *perm != "" {
			o.Permission = *perm
		}
		return o, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for i := range out {
		if out[i].MasterGroup.Users, err = s.groupUsers(ctx, out[i].MasterGroupID); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	s.answer(w, r, orEmpty(out), nil)
}

func (s *Server) setScenarioGroup(w http.ResponseWriter, r *http.Request) {
	u, id, err := s.sharingPath(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := parseBody(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	nested := b.Has("master_group") && !isNull(b.fields["master_group"])
	if nested && !s.NoPython {
		// Вложенную группу со списком людей pydantic проверяет целиком — с Python это делает он.
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
		s.toPython(w, r)
		return
	}
	for _, f := range []string{"master_group_id", "scenario_id", "permission"} {
		b.Required(f)
	}
	group := b.UUID("master_group_id")
	b.UUID("scenario_id")
	level := b.Str("permission", false)
	if nested {
		checkMasterGroup(b)
	}
	b.Str("scenario_name", true)
	for _, f := range []string{"master_group_id", "scenario_id"} {
		if b.Has(f) && isNull(b.fields[f]) {
			b.bad(f, "uuid_type", "UUID input should be a string, bytes or UUID object")
		}
	}
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if err := s.sharing(ctx, u, id); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	g, err := s.group(ctx, *group)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !slices.Contains(roleLevels, *level) {
		s.answer(w, r, nil, badLevel(*level))
		return
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx, `DELETE FROM master_group_scenario_access WHERE scenario_id = $1 AND master_group_id = $2`,
			id, *group); err != nil {
			return struct{}{}, err
		}
		if *level == PermNone {
			return struct{}{}, nil
		}
		_, err := tx.Exec(ctx, `INSERT INTO master_group_scenario_access (scenario_id, master_group_id, permission)
			VALUES ($1, $2, $3)`, id, *group, *level)
		return struct{}{}, err
	})
	s.answer(w, r, groupAccessOut{MasterGroupID: *group, ScenarioID: id, Permission: *level, MasterGroup: &g}, err)
}

func (s *Server) dropScenarioGroup(w http.ResponseWriter, r *http.Request) {
	u, id, err := s.sharingPath(w, r)
	var group uuid.UUID
	if err == nil {
		group, err = PathID(r, "group_id")
	}
	if err == nil {
		err = s.sharing(r.Context(), u, id)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	tag, err := s.DB.Exec(r.Context(), `DELETE FROM master_group_scenario_access WHERE scenario_id = $1 AND master_group_id = $2`,
		id, group)
	if err == nil && tag.RowsAffected() == 0 {
		err = failure{status: http.StatusNotFound, detail: "Право не найдено"}
	}
	s.answer(w, r, map[string]string{"message": "Доступ удалён"}, err)
}

func (s *Server) maxPerm(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "scenario_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	perm, err := s.groupPermission(r.Context(), u.ID, id)
	s.answer(w, r, map[string]string{"max_permission": perm}, err)
}

// checkMasterGroup — MasterGroup во входе: ручка её не читает, поэтому без Python Go проверяет
// только её вид — объект с name и id, users — список объектов или null.
func checkMasterGroup(b *Body) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(b.fields["master_group"], &fields) != nil || fields == nil {
		b.bad("master_group", "model_attributes_type", "Input should be a valid dictionary or object to extract fields from")
		return
	}
	sub := &Body{fields: fields, root: b.top(), loc: append(slices.Clone(b.path()), "master_group")}
	sub.Required("name")
	sub.Str("name", false)
	sub.Required("id")
	sub.UUID("id")
	if sub.Has("id") && isNull(sub.fields["id"]) {
		sub.bad("id", "uuid_type", "UUID input should be a string, bytes or UUID object")
	}
	if sub.Has("users") && !isNull(sub.fields["users"]) {
		sub.AttrObjects("users")
	}
}

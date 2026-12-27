package core

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Права на сценарий — как в app/auth/permissions.py и app/routes/scenarios/access.py.
const (
	PermNone        = "none"
	PermRead        = "read"
	PermEditPartial = "edit_partial"
	PermEditFull    = "edit_full"
	PermAll         = "all"
)

var permRank = map[string]int{PermNone: 0, PermRead: 1, PermEditPartial: 2, PermEditFull: 3, PermAll: 4}

func rank(p string) int { return permRank[p] } // незнакомое — как none

func atLeast(actual, required string) bool { return rank(actual) >= rank(required) }

var (
	noAccess          = failure{status: http.StatusForbidden, detail: "Нет доступа"}
	scenarioNotFound  = failure{status: http.StatusNotFound, detail: "Сценарий не найден"}
	masterRoleMissing = failure{status: http.StatusForbidden, detail: "Требуется роль master"}
)

// Scenario — то, что ручкам нужно знать о сценарии для прав и очереди.
type Scenario struct {
	ID               uuid.UUID
	UserID           *uuid.UUID
	IsSnapshot       bool
	SourceScenarioID *uuid.UUID
	RuleID           *string
	IsTest           bool // копия пробной игры, см. testtable.go
}

func (s *Server) scenario(ctx context.Context, q querier, id uuid.UUID) (Scenario, error) {
	var sc Scenario
	err := q.QueryRow(ctx, `
		SELECT id, user_id, coalesce(is_session_snapshot, false), source_scenario_id, rule_id_str, test_owner_id IS NOT NULL
		FROM scenario WHERE id = $1`, id).Scan(&sc.ID, &sc.UserID, &sc.IsSnapshot, &sc.SourceScenarioID, &sc.RuleID, &sc.IsTest)
	if errors.Is(err, pgx.ErrNoRows) {
		return sc, scenarioNotFound
	}
	return sc, err
}

// RequireMaster — мастер или администратор: администратор и так получает полный доступ к любому сценарию.
func RequireMaster(u User) error {
	if !u.CanBeMaster && !u.IsAdmin {
		return masterRoleMissing
	}
	return nil
}

// permission — право человека на сценарий: создатель и администратор — всё, иначе лучшее из групп,
// где уровень участника ограничивает то, что дано группе.
func (s *Server) permission(ctx context.Context, q querier, u User, sc Scenario) (string, error) {
	if u.IsAdmin || (sc.UserID != nil && *sc.UserID == u.ID) {
		return PermAll, nil
	}
	return s.groupPermission(ctx, u.ID, sc.ID)
}

// groupPermission — лучшее право человека на сценарий по его группам (без владения и администратора).
func (s *Server) groupPermission(ctx context.Context, user, scenario uuid.UUID) (string, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT a.permission, m.permission FROM master_group_scenario_access a
		JOIN user_master_group m ON m.master_group_id = a.master_group_id
		WHERE m.user_id = $1 AND a.scenario_id = $2`, user, scenario)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	best := PermNone
	for rows.Next() {
		var group, member string
		if err := rows.Scan(&group, &member); err != nil {
			return "", err
		}
		got := group
		if rank(member) <= rank(group) {
			got = member
		}
		if _, ok := permRank[got]; ok && rank(got) > rank(best) {
			best = got
		}
	}
	return best, rows.Err()
}

// RequireScenario проверяет право на сценарий. Запущенную копию видят и те, у кого есть право на
// заготовку, а мастер и игроки идущей на ней игры — читают.
func (s *Server) RequireScenario(ctx context.Context, u User, sc Scenario, need string, players bool) (string, error) {
	perm, err := s.permission(ctx, s.DB, u, sc)
	if err != nil {
		return "", err
	}
	if sc.IsSnapshot {
		if atLeast(perm, PermRead) && atLeast(perm, need) {
			return perm, nil
		}
		if sc.SourceScenarioID != nil {
			src, err := s.scenario(ctx, s.DB, *sc.SourceScenarioID)
			if err == nil {
				srcPerm, err := s.permission(ctx, s.DB, u, src)
				if err != nil {
					return "", err
				}
				if atLeast(srcPerm, need) {
					return srcPerm, nil
				}
			} else if !errors.Is(err, scenarioNotFound) {
				return "", err
			}
		}
		if atLeast(PermRead, need) {
			master, err := s.inActiveGame(ctx, sc.ID, u.ID, true)
			if err != nil {
				return "", err
			}
			if master {
				return PermRead, nil
			}
			if players {
				player, err := s.inActiveGame(ctx, sc.ID, u.ID, false)
				if err != nil {
					return "", err
				}
				if player {
					return PermRead, nil
				}
			}
		}
	}
	if !atLeast(perm, need) {
		return "", noAccess
	}
	return perm, nil
}

func (s *Server) inActiveGame(ctx context.Context, scenario, user uuid.UUID, asMaster bool) (bool, error) {
	q := `SELECT EXISTS (SELECT 1 FROM game_session g WHERE g.is_active
		AND (g.scenario_id = $1 OR g.launched_scenario_id = $1) AND g.master_id = $2)`
	if !asMaster {
		q = `SELECT EXISTS (SELECT 1 FROM game_session g JOIN player p ON p.game_session_id = g.id
			WHERE g.is_active AND (g.scenario_id = $1 OR g.launched_scenario_id = $1) AND p.user_id = $2)`
	}
	var yes bool
	return yes, s.DB.QueryRow(ctx, q, scenario, user).Scan(&yes)
}

// Edit — человек, сценарий и место в очереди стола для ручки правки.
type Edit struct {
	User     User
	Scenario Scenario
	Release  func()
}

// ScenarioEdit — общая часть ручек правки: мастер, право на сценарий, очередь стола,
// если по сценарию сейчас играют. Release звать обязательно.
func (s *Server) ScenarioEdit(w http.ResponseWriter, r *http.Request, need string) (Edit, error) {
	e := Edit{Release: func() {}}
	user, err := s.Who(w, r)
	if err != nil {
		return e, err
	}
	if err := RequireMaster(user); err != nil {
		return e, err
	}
	sc, err := s.scenarioFromPath(r)
	if err != nil {
		return e, err
	}
	if _, err := s.RequireScenario(r.Context(), user, sc, need, true); err != nil {
		return e, err
	}
	e.User, e.Scenario = user, sc
	if sc.IsSnapshot {
		release, err := s.LiveQueue(r.Context(), sc.ID)
		if err != nil {
			return e, err
		}
		e.Release = release
	}
	return e, nil
}

// ScenarioRead — мастер с правом чтения.
func (s *Server) ScenarioRead(w http.ResponseWriter, r *http.Request) (User, Scenario, error) {
	user, err := s.Who(w, r)
	if err != nil {
		return user, Scenario{}, err
	}
	if err := RequireMaster(user); err != nil {
		return user, Scenario{}, err
	}
	sc, err := s.scenarioFromPath(r)
	if err != nil {
		return user, sc, err
	}
	_, err = s.RequireScenario(r.Context(), user, sc, PermRead, true)
	return user, sc, err
}

func (s *Server) scenarioFromPath(r *http.Request) (Scenario, error) {
	id, err := PathID(r, "scenario_id")
	if err != nil {
		return Scenario{}, err
	}
	return s.scenario(r.Context(), s.DB, id)
}

// PathID — uuid из пути. Негодный — 422, как у FastAPI.
func PathID(r *http.Request, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(r.PathValue(name))
	if err != nil {
		return uuid.Nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{{
			Type: "uuid_parsing", Loc: []any{"path", name}, Msg: "Input should be a valid UUID",
		}}}
	}
	return id, nil
}

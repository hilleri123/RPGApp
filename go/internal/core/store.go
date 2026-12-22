package core

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// inTx выполняет работу одной транзакцией: либо всё, либо ничего.
func inTx[T any](ctx context.Context, s *Server, work func(pgx.Tx) (T, error)) (T, error) {
	var zero T
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // после Commit ничего не делает
	out, err := work(tx)
	if err != nil {
		return zero, err
	}
	return out, tx.Commit(ctx)
}

// jsonOrNull — значение для колонки json: nil-срез пишется как NULL, а не как "null".
func jsonOrNull[T any](items []T) any {
	if items == nil {
		return nil
	}
	raw, _ := json.Marshal(items)
	return string(raw)
}

// staleCard — объект изменился после того, как его прочитали (как StaleCard у Python).
var staleCard = coded{failure{status: http.StatusConflict, detail: "Объект изменился, пока вы его правили. Сохраните ещё раз."}, "stale_card"}

// launchedDeletable — в запущенном сценарии нельзя удалить то, что скопировано из заготовки.
func launchedDeletable(sc Scenario, source *uuid.UUID) error {
	if sc.IsSnapshot && source != nil {
		return failure{status: http.StatusBadRequest, detail: "Нельзя удалить объект, скопированный из исходного сценария. " +
			"Удалите только добавленные вручную элементы."}
	}
	return nil
}

// checkCard сверяет версию прочитанной карточки с тем, что лежит в базе. nil — не сверять.
// cur — объект, только что прочитанный из базы, без своей версии.
func checkCard(cur any, expected *string) error {
	if expected == nil {
		return nil
	}
	v, err := fingerprint(cur)
	if err != nil {
		return err
	}
	if v != *expected {
		return staleCard
	}
	return nil
}

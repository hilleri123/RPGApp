package core

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	amqp "github.com/rabbitmq/amqp091-go"
)

// События ядра для других сервисов (services/outbox.py). Они пишутся в outbox_event той же
// транзакцией, что и само изменение, а в RabbitMQ уходят отсюда: брокер может лежать, ядро может
// упасть сразу после commit — событие дождётся. Уйти дважды оно может, получатель к этому готов.
// Пишут таблицу финиш на Go, финиш на Python (старая игра) и триггер базы на удаление сессии.

const (
	transcriptQueue = "transcript.events"
	outboxPause     = 5 * time.Second
	outboxBatch     = 50
)

// OutboxWake — канал, по которому Python будит отправку после своего commit (outbox.wake).
const OutboxWake = "core:outbox"

// Outbox отправляет события сервису transcript с подтверждением брокера.
type Outbox struct {
	URL string
	Log *slog.Logger

	wake    chan struct{}
	once    sync.Once
	conn    *amqp.Connection
	channel *amqp.Channel
}

func (o *Outbox) wakeup() chan struct{} {
	o.once.Do(func() { o.wake = make(chan struct{}, 1) })
	return o.wake
}

// Wake — после commit с событием: не ждать следующей проверки.
func (o *Outbox) Wake() {
	if o == nil {
		return
	}
	select {
	case o.wakeup() <- struct{}{}:
	default:
	}
}

// outboxLoop — publisher: отправить всё, потом ждать пробуждения или 5 секунд.
func (s *Server) outboxLoop(ctx context.Context) {
	o := s.Outbox
	if o == nil || o.URL == "" {
		return
	}
	defer o.drop()
	trouble := ""
	for {
		err := func() error {
			for {
				n, err := s.flushOutbox(ctx)
				if err != nil || n == 0 {
					return err
				}
			}
		}()
		switch {
		case err != nil && ctx.Err() == nil && err.Error() != trouble:
			// Одна и та же беда — одна запись в журнале.
			o.Log.Warn("события не ушли, повторю", "err", err)
			trouble = err.Error()
		case err == nil:
			trouble = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-o.wakeup():
		case <-time.After(outboxPause):
		}
	}
}

// flushOutbox — flush: накопившееся по порядку, каждое событие удаляется после подтверждения брокера.
func (s *Server) flushOutbox(ctx context.Context) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, event, session_id FROM outbox_event ORDER BY id LIMIT $1`, outboxBatch)
	if err != nil {
		return 0, err
	}
	type event struct {
		id      int64
		name    string
		session uuid.UUID
	}
	events, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (event, error) {
		var e event
		return e, r.Scan(&e.id, &e.name, &e.session)
	})
	if err != nil {
		return 0, err
	}
	for _, e := range events {
		body, _ := json.Marshal(map[string]string{"event": e.name, "session_id": e.session.String()})
		if err := s.Outbox.publish(ctx, body); err != nil {
			return 0, err
		}
		if _, err := s.DB.Exec(ctx, `DELETE FROM outbox_event WHERE id = $1`, e.id); err != nil {
			return 0, err
		}
	}
	return len(events), nil
}

// publish — publish_transcript_event: вернулись без ошибки — брокер событие сохранил.
func (o *Outbox) publish(ctx context.Context, body []byte) error {
	var err error
	for try := 0; try < 2; try++ {
		if err = o.ready(); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		var confirm *amqp.DeferredConfirmation
		confirm, err = o.channel.PublishWithDeferredConfirmWithContext(ctx, "", transcriptQueue, false, false,
			amqp.Publishing{ContentType: "application/json", DeliveryMode: amqp.Persistent, Body: body})
		if err == nil {
			var acked bool
			acked, err = confirm.WaitContext(ctx)
			if err == nil && !acked {
				err = errors.New("брокер не принял событие")
			}
		}
		cancel()
		if err == nil {
			return nil
		}
		o.drop()
	}
	return err
}

func (o *Outbox) ready() error {
	if o.channel != nil && !o.channel.IsClosed() {
		return nil
	}
	o.drop()
	conn, err := amqp.Dial(o.URL)
	if err != nil {
		return err
	}
	channel, err := conn.Channel()
	if err == nil {
		err = channel.Confirm(false)
	}
	if err == nil {
		_, err = channel.QueueDeclare(transcriptQueue, true, false, false, false, nil)
	}
	if err != nil {
		conn.Close()
		return err
	}
	o.conn, o.channel = conn, channel
	return nil
}

func (o *Outbox) drop() {
	if o.conn != nil {
		o.conn.Close()
	}
	o.conn, o.channel = nil, nil
}

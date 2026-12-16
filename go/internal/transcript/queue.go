package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	// EventsQueue — шаги сборки. Сюда пишут ядро и сам сервис.
	EventsQueue = "transcript.events"
	// ReportsQueue читает бот.
	ReportsQueue = "bot.reports"

	retrySuffix = ".retry"
	deadSuffix  = ".dead"

	maxTries    = 5
	triesHeader = "x-tries"
)

// Broker связывает сервис с RabbitMQ. Очередь событий, к ней — очередь ожидания перед
// повтором и очередь для того, что не вышло ни разу.
type Broker struct {
	URL        string
	Store      *Store
	Handle     func(context.Context, Event) error
	Failed     func(context.Context, Event, error) error
	RetryAfter time.Duration
	Log        *slog.Logger
}

// Run держит отправку и приём до конца ctx. Брокер может пропадать и появляться.
func (b *Broker) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() { defer close(done); b.keep(ctx, "отправка событий", b.publish) }()
	b.keep(ctx, "приём событий", b.consume)
	<-done
}

func (b *Broker) keep(ctx context.Context, what string, work func(context.Context, *amqp.Channel) error) {
	last := ""
	for ctx.Err() == nil {
		started := time.Now()
		err := b.connected(ctx, work)
		if ctx.Err() != nil {
			return
		}
		if text := err.Error(); text != last || time.Since(started) > time.Minute { // одна и та же беда — одна строка
			b.Log.Warn(what+" прервалась, переподключаюсь", "err", err)
			last = text
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
}

func (b *Broker) connected(ctx context.Context, work func(context.Context, *amqp.Channel) error) error {
	connection, err := amqp.Dial(b.URL)
	if err != nil {
		return err
	}
	defer connection.Close()
	channel, err := connection.Channel()
	if err != nil {
		return err
	}
	for _, queue := range []string{EventsQueue, EventsQueue + deadSuffix, ReportsQueue} {
		if _, err := channel.QueueDeclare(queue, true, false, false, false, nil); err != nil {
			return err
		}
	}
	// Полежав здесь, событие само возвращается в основную очередь.
	if _, err := channel.QueueDeclare(EventsQueue+retrySuffix, true, false, false, false, amqp.Table{
		"x-dead-letter-exchange": "", "x-dead-letter-routing-key": EventsQueue,
	}); err != nil {
		return err
	}
	if err := channel.Confirm(false); err != nil {
		return err
	}
	return work(ctx, channel)
}

// send отдаёт сообщение и ждёт, пока брокер его сохранит.
func send(ctx context.Context, channel *amqp.Channel, queue string, message amqp.Publishing) error {
	message.ContentType, message.DeliveryMode = "application/json", amqp.Persistent
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	confirm, err := channel.PublishWithDeferredConfirmWithContext(ctx, "", queue, false, false, message)
	if err != nil {
		return err
	}
	if saved, err := confirm.WaitContext(ctx); err != nil {
		return err
	} else if !saved {
		return errors.New("брокер не принял сообщение")
	}
	return nil
}

// publish отправляет события из базы по порядку. Упадём между отправкой и удалением —
// событие уйдёт дважды, и это безвредно.
func (b *Broker) publish(ctx context.Context, channel *amqp.Channel) error {
	type row struct {
		ID    int64
		Queue string
		Body  []byte
	}
	closed := channel.NotifyClose(make(chan *amqp.Error, 1))
	for {
		rows, _ := b.Store.db.Query(ctx, `SELECT id, queue, body FROM outbox ORDER BY id LIMIT 50`)
		events, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
		if err != nil {
			return err
		}
		for _, e := range events {
			if err := send(ctx, channel, e.Queue, amqp.Publishing{Body: e.Body}); err != nil {
				return err
			}
			if _, err := b.Store.db.Exec(ctx, `DELETE FROM outbox WHERE id = $1`, e.ID); err != nil {
				return err
			}
		}
		if len(events) > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-closed:
			return lost(err)
		case <-b.Store.wake:
		case <-time.After(5 * time.Second):
		}
	}
}

func lost(err *amqp.Error) error {
	if err == nil {
		return errors.New("соединение закрыто")
	}
	return err
}

// consume выполняет события по одному: два XeLaTeX разом слабый сервер не вытянет.
func (b *Broker) consume(ctx context.Context, channel *amqp.Channel) error {
	if err := channel.Qos(1, 0, false); err != nil {
		return err
	}
	messages, err := channel.Consume(EventsQueue, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case message, open := <-messages:
			if !open {
				return lost(nil)
			}
			if err := b.process(ctx, channel, message); err != nil {
				return err
			}
		}
	}
}

func (b *Broker) process(ctx context.Context, channel *amqp.Channel, message amqp.Delivery) error {
	var event Event
	trouble := json.Unmarshal(message.Body, &event)
	if trouble != nil {
		trouble = permanentError{trouble}
	} else {
		trouble = b.Handle(ctx, event)
	}
	if ctx.Err() != nil { // сервис останавливают: не подтверждаем, событие придёт снова
		return ctx.Err()
	}
	if trouble == nil {
		return message.Ack(false)
	}
	tries, _ := message.Headers[triesHeader].(int32)
	tries++
	again := amqp.Publishing{Body: message.Body, Headers: amqp.Table{triesHeader: tries}}
	queue := EventsQueue + retrySuffix
	var final permanentError
	if errors.As(trouble, &final) || tries >= maxTries {
		b.Log.Error("шаг не вышел", "event", event.Event, "session", event.SessionID, "err", trouble)
		if err := b.Failed(ctx, event, trouble); err != nil {
			return err
		}
		queue = EventsQueue + deadSuffix
		again.Headers["x-error"] = cut(trouble.Error(), 500)
	} else {
		b.Log.Warn("шаг не вышел, повторю", "event", event.Event, "session", event.SessionID, "try", tries, "err", trouble)
		again.Expiration = milliseconds(b.RetryAfter)
	}
	if err := send(ctx, channel, queue, again); err != nil {
		return err
	}
	return message.Ack(false)
}

func milliseconds(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

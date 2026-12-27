package core

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

// Уведомления бота Telegram идут через RabbitMQ, как у ядра на Python
// (app/infrastructure/rabbitmq.py, publish_bot_event): ответа никто не ждёт.

const (
	botExchange   = "rpg.events"
	botQueue      = "bot.notify"
	botRoutingKey = "bot.notify"
)

// Bot отправляет боту события. Брокер может лежать: тогда событие теряется, а дело — нет.
type Bot struct {
	URL string
	Log *slog.Logger

	mu      sync.Mutex
	conn    *amqp.Connection
	channel *amqp.Channel
}

// Send ставит событие в очередь бота в фоне: лобби и заявки не ждут брокер.
func (b *Bot) Send(event any) {
	if b == nil || b.URL == "" {
		return
	}
	go func() {
		if err := b.Deliver(event); err != nil {
			b.Log.Warn("событие боту не ушло", "err", err)
		}
	}()
}

// Deliver — отправить и дождаться: ошибка значит, что брокер сообщения не взял.
func (b *Bot) Deliver(event any) error {
	if b == nil || b.URL == "" {
		return errors.New("брокер не настроен")
	}
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return b.publish(body)
}

func (b *Bot) publish(body []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var err error
	for try := 0; try < 2; try++ {
		if err = b.ready(); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = b.channel.PublishWithContext(ctx, botExchange, botRoutingKey, false, false, amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			// Уведомление «сессия началась» через час бессмысленно.
			Expiration: "3600000",
			Body:       body,
		})
		cancel()
		if err == nil {
			return nil
		}
		b.drop()
	}
	return err
}

func (b *Bot) ready() error {
	if b.channel != nil && !b.channel.IsClosed() {
		return nil
	}
	b.drop()
	conn, err := amqp.Dial(b.URL)
	if err != nil {
		return err
	}
	channel, err := conn.Channel()
	if err == nil {
		err = channel.ExchangeDeclare(botExchange, "direct", true, false, false, false, nil)
	}
	if err == nil {
		// Очередь объявляем и здесь: события, отправленные до первого запуска бота, не пропадут.
		_, err = channel.QueueDeclare(botQueue, true, false, false, false, nil)
	}
	if err == nil {
		err = channel.QueueBind(botQueue, botRoutingKey, botExchange, false, nil)
	}
	if err != nil {
		conn.Close()
		return err
	}
	b.conn, b.channel = conn, channel
	return nil
}

func (b *Bot) drop() {
	if b.conn != nil {
		b.conn.Close()
	}
	b.conn, b.channel = nil, nil
}

// telegramIDs — Telegram тех из людей, у кого он привязан (_telegram_ids на Python).
func (s *Server) telegramIDs(ctx context.Context, users ...uuid.UUID) ([]int64, error) {
	var ids []int64
	rows, err := s.DB.Query(ctx, `SELECT telegram_id FROM "user" WHERE id = ANY($1) AND telegram_id IS NOT NULL`, users)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// tellBot — по событию на каждый привязанный Telegram. Ошибка базы уведомление просто отменяет.
func (s *Server) tellBot(users []uuid.UUID, event func(telegram int64) any) {
	if s.Bot == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ids, err := s.telegramIDs(ctx, users...)
		if err != nil {
			s.Log.Warn("не нашёл Telegram для уведомления", "err", err)
			return
		}
		for _, id := range ids {
			s.Bot.Send(event(id))
		}
	}()
}

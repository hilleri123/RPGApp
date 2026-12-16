package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

//go:embed schema.sql
var schemaSQL string

const (
	sessionLife = 14 * 24 * time.Hour
	linkLife    = 5 * time.Minute
)

var (
	ErrNotFound = errors.New("не найдено")
	ErrPassword = errors.New("неверное имя или пароль")
	ErrTaken    = errors.New("занято")
)

// Account — учётная запись. id совпадает с id пользователя в ядре.
type Account struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Email       *string `json:"email"`
	TelegramID  *int64  `json:"telegram_id"`
	Username    *string `json:"username"`
	HasPassword bool    `json:"has_password"`
}

const accountColumns = `id::text, name, email, telegram_id, username, password_hash IS NOT NULL`

func scanAccount(row pgx.Row) (Account, error) {
	var a Account
	err := row.Scan(&a.ID, &a.Name, &a.Email, &a.TelegramID, &a.Username, &a.HasPassword)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

type Store struct {
	db *pgxpool.Pool
}

var schemaName = regexp.MustCompile(`^[a-z_]+$`)

// OpenStore подключается к базе и создаёт таблицы в своей схеме.
func OpenStore(ctx context.Context, dsn, schema string) (*Store, error) {
	if !schemaName.MatchString(schema) {
		return nil, fmt.Errorf("плохое имя схемы: %q", schema)
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	config.MaxConns = 5
	config.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+schema); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(ctx, schemaSQL); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() { s.db.Close() }

func newToken() (string, []byte) {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw) // по документации не возвращает ошибку
	token := base64.RawURLEncoding.EncodeToString(raw)
	return token, hashToken(token)
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// taken превращает нарушение уникальности в понятную ошибку.
func taken(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		if strings.Contains(pg.ConstraintName, "email") {
			return fmt.Errorf("%w: этот email уже зарегистрирован", ErrTaken)
		}
		return fmt.Errorf("%w: такая учётная запись уже есть", ErrTaken)
	}
	return err
}

// freeName не даёт завести второе такое же имя: по нему входят с паролем.
// Блокировка до конца транзакции, чтобы двое не заняли имя одновременно.
func freeName(ctx context.Context, tx pgx.Tx, name, except string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, name); err != nil {
		return err
	}
	var busy bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account WHERE name = $1 AND id::text <> $2)`, name, except).Scan(&busy)
	if err == nil && busy {
		return fmt.Errorf("%w: это имя уже занято", ErrTaken)
	}
	return err
}

func (s *Store) Account(ctx context.Context, id string) (Account, error) {
	return scanAccount(s.db.QueryRow(ctx, `SELECT `+accountColumns+` FROM account WHERE id = $1`, id))
}

func (s *Store) Register(ctx context.Context, name string, email *string, password string) (account Account, err error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return account, err
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := freeName(ctx, tx, name, ""); err != nil {
			return err
		}
		account, err = scanAccount(tx.QueryRow(ctx,
			`INSERT INTO account (id, name, email, password_hash) VALUES (gen_random_uuid(), $1, $2, $3) RETURNING `+accountColumns,
			name, email, string(hash)))
		return taken(err)
	})
	return account, err
}

// Чтобы по времени ответа нельзя было узнать, есть ли такое имя.
var nobody, _ = bcrypt.GenerateFromPassword([]byte("nobody"), bcrypt.DefaultCost)

// ByPassword ищет учётную запись по имени. Тёзки бывают: имена из Telegram не уникальны.
func (s *Store) ByPassword(ctx context.Context, name, password string) (Account, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id::text, password_hash FROM account WHERE name = $1 AND password_hash IS NOT NULL ORDER BY created_at LIMIT 5`, name)
	if err != nil {
		return Account{}, err
	}
	type candidate struct{ ID, Hash string }
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
	if err != nil {
		return Account{}, err
	}
	for _, c := range found {
		if bcrypt.CompareHashAndPassword([]byte(c.Hash), []byte(password)) == nil {
			return s.Account(ctx, c.ID)
		}
	}
	if len(found) == 0 {
		_ = bcrypt.CompareHashAndPassword(nobody, []byte(password))
	}
	return Account{}, ErrPassword
}

// ByTelegram находит или заводит учётную запись. Если по @username уже есть запись
// без привязки, привязывает её: так мастер приглашает людей заранее.
func (s *Store) ByTelegram(ctx context.Context, p Person) (account Account, created bool, err error) {
	var username *string
	if p.Username != "" {
		username = &p.Username
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, p.ID); err != nil {
			return err
		}
		var id string
		err := tx.QueryRow(ctx,
			`SELECT id::text FROM account
			 WHERE telegram_id = $1 OR (telegram_id IS NULL AND lower(username) = lower($2))
			 ORDER BY telegram_id NULLS LAST LIMIT 1`, p.ID, username).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		created = err != nil
		// В Telegram имя одно на всех: у прежнего владельца оно больше не его.
		if _, err := tx.Exec(ctx, `UPDATE account SET username = NULL WHERE lower(username) = lower($1) AND id::text <> $2`,
			username, id); err != nil {
			return err
		}
		if created {
			account, err = scanAccount(tx.QueryRow(ctx,
				`INSERT INTO account (id, name, telegram_id, username) VALUES (gen_random_uuid(), $1, $2, $3) RETURNING `+accountColumns,
				p.fullName(), p.ID, username))
			return taken(err)
		}
		// Имя с паролем не трогаем: по нему входят.
		account, err = scanAccount(tx.QueryRow(ctx,
			`UPDATE account SET
			   username = COALESCE($2, username),
			   name = CASE WHEN telegram_id IS NULL AND password_hash IS NULL THEN $4 ELSE name END,
			   telegram_id = $3
			 WHERE id::text = $1 RETURNING `+accountColumns, id, username, p.ID, p.fullName()))
		return taken(err)
	})
	return account, created, err
}

// Field — поле правки: не передано — не трогать, null — очистить.
type Field[T any] struct {
	Set   bool
	Value *T
}

func (f *Field[T]) UnmarshalJSON(raw []byte) error {
	f.Set = true
	return json.Unmarshal(raw, &f.Value)
}

// Change — правка учётной записи.
type Change struct {
	Name        *string       `json:"name"`
	Email       Field[string] `json:"email"`
	TelegramID  Field[int64]  `json:"telegram_id"`
	Password    *string       `json:"password"`
	OldPassword *string       `json:"old_password"`
	// Сбросить пароль, не зная старого: так делает администратор.
	Reset bool `json:"reset"`
	// Вход, который остаётся после смены пароля; остальные закрываются.
	KeepRefresh string `json:"keep_refresh"`
}

func (s *Store) Change(ctx context.Context, id string, c Change) (account Account, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var old *string
		var oldName string
		err := tx.QueryRow(ctx, `SELECT password_hash, name FROM account WHERE id = $1 FOR UPDATE`, id).Scan(&old, &oldName)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if c.Password != nil {
			if old != nil && !c.Reset &&
				(c.OldPassword == nil || bcrypt.CompareHashAndPassword([]byte(*old), []byte(*c.OldPassword)) != nil) {
				return ErrPassword
			}
			hash, err := bcrypt.GenerateFromPassword([]byte(*c.Password), bcrypt.DefaultCost)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE account SET password_hash = $2 WHERE id = $1`, id, string(hash)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM session WHERE account_id = $1 AND token_hash <> $2`,
				id, hashToken(c.KeepRefresh)); err != nil {
				return err
			}
		}
		// Тёзки из Telegram уже есть: прежнее имя сохранить можно, занять чужое — нет.
		if c.Name != nil && *c.Name != oldName {
			if err := freeName(ctx, tx, *c.Name, id); err != nil {
				return err
			}
		}
		account, err = scanAccount(tx.QueryRow(ctx,
			`UPDATE account SET
			   name = COALESCE($2, name),
			   email = CASE WHEN $3 THEN $4 ELSE email END,
			   telegram_id = CASE WHEN $5 THEN $6 ELSE telegram_id END
			 WHERE id = $1 RETURNING `+accountColumns,
			id, c.Name, c.Email.Set, c.Email.Value, c.TelegramID.Set, c.TelegramID.Value))
		return taken(err)
	})
	return account, err
}

// Imported — запись из ядра: до появления auth учётные записи жили там.
type Imported struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Email        *string `json:"email"`
	PasswordHash *string `json:"password_hash"`
	TelegramID   *int64  `json:"telegram_id"`
	Username     *string `json:"username"`
}

// Import добавляет недостающих. Тех, кто уже есть, не меняет: здесь данные свежее.
func (s *Store) Import(ctx context.Context, people []Imported) (added int64, skipped []string, err error) {
	for _, p := range people {
		done, err := s.db.Exec(ctx,
			`INSERT INTO account (id, name, email, password_hash, telegram_id, username)
			 VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
			p.ID, p.Name, p.Email, p.PasswordHash, p.TelegramID, p.Username)
		if err != nil {
			return added, skipped, err
		}
		added += done.RowsAffected()
		if done.RowsAffected() == 0 {
			if _, err := s.Account(ctx, p.ID); errors.Is(err, ErrNotFound) {
				skipped = append(skipped, p.ID)
			}
		}
	}
	return added, skipped, nil
}

// StartSession открывает вход и возвращает токен обновления.
func (s *Store) StartSession(ctx context.Context, accountID string) (string, time.Time, error) {
	if _, err := s.db.Exec(ctx, `DELETE FROM session WHERE expires_at < now()`); err != nil {
		return "", time.Time{}, err
	}
	token, hash := newToken()
	expires := time.Now().Add(sessionLife)
	_, err := s.db.Exec(ctx, `INSERT INTO session (id, account_id, token_hash, expires_at) VALUES (gen_random_uuid(), $1, $2, $3)`,
		accountID, hash, expires)
	return token, expires, err
}

// ContinueSession продлевает вход. Сам токен не меняется: у человека открыто несколько вкладок,
// и смена токена в одной выкинула бы остальные.
func (s *Store) ContinueSession(ctx context.Context, token string) (Account, time.Time, error) {
	expires := time.Now().Add(sessionLife)
	var id string
	err := s.db.QueryRow(ctx,
		`UPDATE session SET expires_at = $2 WHERE token_hash = $1 AND expires_at > now() RETURNING account_id::text`,
		hashToken(token), expires).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, expires, ErrNotFound
	} else if err != nil {
		return Account{}, expires, err
	}
	account, err := s.Account(ctx, id)
	return account, expires, err
}

func (s *Store) EndSession(ctx context.Context, token string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM session WHERE token_hash = $1`, hashToken(token))
	return err
}

func (s *Store) CreateLink(ctx context.Context, p Person) (string, error) {
	person, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM login_link WHERE expires_at < now()`); err != nil {
		return "", err
	}
	token, hash := newToken()
	_, err = s.db.Exec(ctx, `INSERT INTO login_link (token_hash, person, expires_at) VALUES ($1, $2, $3)`,
		hash, pgtype.Text{String: string(person), Valid: true}, time.Now().Add(linkLife))
	return token, err
}

// UseLink сжигает ссылку: два входа по одной не пройдут.
func (s *Store) UseLink(ctx context.Context, token string) (p Person, err error) {
	var raw string
	err = s.db.QueryRow(ctx, `DELETE FROM login_link WHERE token_hash = $1 AND expires_at > now() RETURNING person::text`,
		hashToken(token)).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	} else if err != nil {
		return p, err
	}
	return p, json.Unmarshal([]byte(raw), &p)
}

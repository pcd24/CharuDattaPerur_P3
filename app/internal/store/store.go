// Package store is the Postgres persistence layer. All SQL lives here.
package store

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Store wraps a connection pool.
type Store struct{ Pool *pgxpool.Pool }

// Open connects, retrying while the database starts, then migrates.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	var pool *pgxpool.Pool
	for attempt := 0; ; attempt++ {
		pool, err = pgxpool.NewWithConfig(ctx, cfg)
		if err == nil {
			if err = pool.Ping(ctx); err == nil {
				break
			}
			pool.Close()
		}
		if attempt >= 60 {
			return nil, fmt.Errorf("database not reachable: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	s := &Store{Pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// migrate applies the schema under an advisory lock, so two replicas that
// start together do not race on CREATE TABLE.
func (s *Store) migrate(ctx context.Context) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(727001)"); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock(727001)") //nolint:errcheck
	_, err = conn.Exec(ctx, schema)
	return err
}

// IsUniqueViolation reports a unique-constraint error.
func IsUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// ---------- rule sets ----------

// RuleSetRow is a stored rule set version.
type RuleSetRow struct {
	Version          int64      `json:"version"`
	Body             string     `json:"-"`
	Checksum         string     `json:"checksum"`
	Description      string     `json:"description"`
	CreatedAt        time.Time  `json:"created_at"`
	FirstPublishedAt *time.Time `json:"first_published_at,omitempty"`
}

func (s *Store) CreateRuleSet(ctx context.Context, body, checksum, desc string) (RuleSetRow, error) {
	r := RuleSetRow{Body: body, Checksum: checksum, Description: desc}
	err := s.Pool.QueryRow(ctx,
		`INSERT INTO rule_sets (body, checksum, description) VALUES ($1,$2,$3) RETURNING version, created_at`,
		body, checksum, desc).Scan(&r.Version, &r.CreatedAt)
	return r, err
}

func (s *Store) GetRuleSet(ctx context.Context, v int64) (RuleSetRow, error) {
	r := RuleSetRow{Version: v}
	err := s.Pool.QueryRow(ctx,
		`SELECT body, checksum, description, created_at, first_published_at FROM rule_sets WHERE version=$1`, v).
		Scan(&r.Body, &r.Checksum, &r.Description, &r.CreatedAt, &r.FirstPublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// Active returns the published version and its epoch (version 0 = none).
func (s *Store) Active(ctx context.Context) (version, epoch int64, err error) {
	var v *int64
	err = s.Pool.QueryRow(ctx, `SELECT version, epoch FROM active_rule_set`).Scan(&v, &epoch)
	if v != nil {
		version = *v
	}
	return
}

// Publish makes version v the active one in a single transaction (one row
// update), records it in the publish log, and notifies every replica. The
// NOTIFY is delivered only if the transaction commits.
func (s *Store) Publish(ctx context.Context, v int64) (epoch int64, err error) {
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE rule_sets SET first_published_at = COALESCE(first_published_at, now()) WHERE version=$1`, v)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if err := tx.QueryRow(ctx,
			`UPDATE active_rule_set SET version=$1, epoch=epoch+1, published_at=now() RETURNING epoch`, v).Scan(&epoch); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO publish_log (epoch, version) VALUES ($1,$2)`, epoch, v); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `SELECT pg_notify('rule_set_published', $1)`, fmt.Sprint(epoch))
		return err
	})
	return
}

// Heartbeat records which rule set this replica has loaded.
func (s *Store) Heartbeat(ctx context.Context, id string, version, epoch int64) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO replicas (id, loaded_version, loaded_epoch, heartbeat_at) VALUES ($1,$2,$3,now())
		ON CONFLICT (id) DO UPDATE SET loaded_version=EXCLUDED.loaded_version, loaded_epoch=EXCLUDED.loaded_epoch, heartbeat_at=now()`,
		id, version, epoch)
	return err
}

// ReplicaRow is a live replica's state.
type ReplicaRow struct {
	ID            string    `json:"id"`
	LoadedVersion int64     `json:"loaded_version"`
	LoadedEpoch   int64     `json:"loaded_epoch"`
	HeartbeatAt   time.Time `json:"heartbeat_at"`
}

// LiveReplicas lists replicas that sent a heartbeat in the last `within`.
func (s *Store) LiveReplicas(ctx context.Context, within time.Duration) ([]ReplicaRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, COALESCE(loaded_version,0), loaded_epoch, heartbeat_at FROM replicas
		WHERE heartbeat_at > now() - make_interval(secs => $1) ORDER BY id`, within.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ReplicaRow, error) {
		var x ReplicaRow
		err := r.Scan(&x.ID, &x.LoadedVersion, &x.LoadedEpoch, &x.HeartbeatAt)
		return x, err
	})
}

// ---------- quotes ----------

// QuoteRow is a stored quote.
type QuoteRow struct {
	ID         string
	Version    int64
	CustomerID string
	BranchID   string
	PricedAt   time.Time
	Lines      json.RawMessage
	Context    json.RawMessage
	Result     json.RawMessage
	Total      int64
	TraceHash  string
	Replica    string
}

func (s *Store) InsertQuote(ctx context.Context, q *QuoteRow) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO quotes (id, rule_set_version, customer_id, branch_id, priced_at, lines, context, result, total, trace_hash, replica)
		VALUES ($1,$2,NULLIF($3,''),NULLIF($4,''),$5,$6,$7,$8,$9,$10,$11)`,
		q.ID, q.Version, q.CustomerID, q.BranchID, q.PricedAt, q.Lines, q.Context, q.Result, q.Total, q.TraceHash, q.Replica)
	return err
}

func (s *Store) GetQuote(ctx context.Context, id string) (*QuoteRow, error) {
	q := &QuoteRow{ID: id}
	err := s.Pool.QueryRow(ctx, `SELECT rule_set_version, COALESCE(customer_id,''), COALESCE(branch_id,''), priced_at, lines, context, result, total, trace_hash, replica
		FROM quotes WHERE id=$1`, id).
		Scan(&q.Version, &q.CustomerID, &q.BranchID, &q.PricedAt, &q.Lines, &q.Context, &q.Result, &q.Total, &q.TraceHash, &q.Replica)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return q, err
}

// ---------- customer context ----------

// Querier is satisfied by the pool and by a transaction.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// CustomerContext returns the number of live orders (CONFIRMED, or PENDING
// and not expired) the customer has in [monthStart, monthEnd), and the limited
// rules the customer has a live claim on inside each claim's window.
func CustomerContext(ctx context.Context, q Querier, customer string, monthStart, monthEnd time.Time) (visits int, used []string, err error) {
	err = q.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM orders o WHERE o.customer_id=$1 AND o.created_at >= $2 AND o.created_at < $3
		    AND (o.status='CONFIRMED' OR (o.status='PENDING' AND o.expires_at > now()))),
		COALESCE((SELECT array_agg(DISTINCT c.rule_id ORDER BY c.rule_id) FROM customer_claims c JOIN orders o ON o.id=c.order_id
		    WHERE c.customer_id=$1 AND c.created_at > now() - make_interval(days => c.window_days)
		    AND (o.status='CONFIRMED' OR (o.status='PENDING' AND o.expires_at > now()))), '{}')`,
		customer, monthStart, monthEnd).Scan(&visits, &used)
	return
}

// ---------- orders ----------

// OrderRow is a stored order.
type OrderRow struct {
	ID, IdempotencyKey, RequestHash, QuoteID, CustomerID, BranchID string
	Version                                                        int64
	Status                                                         string
	CreatedAt, ExpiresAt                                           time.Time
	Lines, Context, Result                                         json.RawMessage
	Total, QuoteTotal                                              int64
	ResponseStatus                                                 int
	Response                                                       json.RawMessage
}

// LockCustomer creates the customer row if needed and locks it until the
// transaction ends. Concurrent redemptions for one customer, from any
// replica, queue here; different customers never wait for each other.
func LockCustomer(ctx context.Context, tx pgx.Tx, id string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO customers (id) VALUES ($1) ON CONFLICT DO NOTHING`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM customers WHERE id=$1 FOR UPDATE`, id)
	return err
}

// OrderByKey returns the order stored under an idempotency key.
func OrderByKey(ctx context.Context, q Querier, key string) (*OrderRow, error) {
	o := &OrderRow{IdempotencyKey: key}
	err := q.QueryRow(ctx, `SELECT id, request_hash, response_status, response FROM orders WHERE idempotency_key=$1`, key).
		Scan(&o.ID, &o.RequestHash, &o.ResponseStatus, &o.Response)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return o, err
}

func InsertOrder(ctx context.Context, tx pgx.Tx, o *OrderRow, claims []Claim) error {
	_, err := tx.Exec(ctx, `INSERT INTO orders (id, idempotency_key, request_hash, quote_id, customer_id, branch_id, rule_set_version, status,
		created_at, expires_at, lines, context, result, total, quote_total, response_status, response)
		VALUES ($1,$2,$3,$4,NULLIF($5,''),NULLIF($6,''),$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
		o.ID, o.IdempotencyKey, o.RequestHash, o.QuoteID, o.CustomerID, o.BranchID, o.Version, o.Status,
		o.CreatedAt, o.ExpiresAt, o.Lines, o.Context, o.Result, o.Total, o.QuoteTotal, o.ResponseStatus, o.Response)
	if err != nil {
		return err
	}
	for _, c := range claims {
		if _, err := tx.Exec(ctx, `INSERT INTO customer_claims (order_id, rule_id, customer_id, window_days, created_at) VALUES ($1,$2,$3,$4,$5)`,
			o.ID, c.RuleID, o.CustomerID, c.WindowDays, o.CreatedAt); err != nil {
			return err
		}
	}
	return nil
}

// Claim is a once-per-N-days offer used by an order.
type Claim struct {
	RuleID     string
	WindowDays int
}

// GetOrder returns an order (optionally locking it).
func GetOrder(ctx context.Context, q Querier, id string, forUpdate bool) (*OrderRow, error) {
	sql := `SELECT id, idempotency_key, quote_id, COALESCE(customer_id,''), COALESCE(branch_id,''), rule_set_version, status, created_at, expires_at,
		lines, context, result, total, quote_total FROM orders WHERE id=$1`
	if forUpdate {
		sql += " FOR UPDATE"
	}
	o := &OrderRow{}
	err := q.QueryRow(ctx, sql, id).Scan(&o.ID, &o.IdempotencyKey, &o.QuoteID, &o.CustomerID, &o.BranchID, &o.Version, &o.Status,
		&o.CreatedAt, &o.ExpiresAt, &o.Lines, &o.Context, &o.Result, &o.Total, &o.QuoteTotal)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return o, err
}

// SetOrderStatus moves an order from PENDING to `to`. Confirming requires the
// hold not to have expired, judged by the database clock.
func (s *Store) SetOrderStatus(ctx context.Context, id, to string) (status string, changed bool, err error) {
	cond := ""
	if to == "CONFIRMED" {
		cond = " AND expires_at > now()"
	}
	err = s.Pool.QueryRow(ctx, `UPDATE orders SET status=$2, confirmed_at = CASE WHEN $2='CONFIRMED' THEN now() END
		WHERE id=$1 AND status='PENDING'`+cond+` RETURNING status`, id, to).Scan(&status)
	if err == nil {
		return status, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, err
	}
	o, err := GetOrder(ctx, s.Pool, id, false)
	if err != nil {
		return "", false, err
	}
	if o.Status == "PENDING" && to == "CONFIRMED" { // hold has expired
		return "EXPIRED", false, nil
	}
	return o.Status, false, nil
}

// ExpireHolds marks expired PENDING orders as EXPIRED. Claims already stop
// counting at expires_at; this only keeps the status column truthful.
func (s *Store) ExpireHolds(ctx context.Context) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE orders SET status='EXPIRED' WHERE status='PENDING' AND expires_at <= now()`)
	return tag.RowsAffected(), err
}

// InsertReturn books a returned line once.
func InsertReturn(ctx context.Context, tx pgx.Tx, orderID, lineID string, refund int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO order_returns (order_id, line_id, refund) VALUES ($1,$2,$3)`, orderID, lineID, refund)
	return err
}

// OrdersBetween lists confirmed orders in [from, to) for simulation.
func (s *Store) OrdersBetween(ctx context.Context, from, to time.Time, limit int) ([]OrderRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, lines, context, total FROM orders WHERE status='CONFIRMED' AND created_at >= $1 AND created_at < $2
		ORDER BY created_at, id LIMIT $3`, from, to, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (OrderRow, error) {
		var o OrderRow
		err := r.Scan(&o.ID, &o.Lines, &o.Context, &o.Total)
		return o, err
	})
}

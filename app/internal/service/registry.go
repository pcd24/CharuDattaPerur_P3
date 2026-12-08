package service

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"promoengine/internal/rules"
	"promoengine/internal/store"
)

// active is what one replica prices with right now. It is swapped as a whole
// through an atomic pointer: a request loads the pointer once and uses that
// one compiled version for the entire quote, so no quote can mix two
// versions.
type active struct {
	c     *rules.Compiled
	epoch int64
}

// Registry caches compiled versions (immutable, so caching is always safe)
// and tracks the active one.
type Registry struct {
	st      *store.Store
	replica string
	log     *slog.Logger
	cur     atomic.Pointer[active]
	mu      sync.Mutex
	cache   map[int64]*rules.Compiled
}

func NewRegistry(st *store.Store, replica string, log *slog.Logger) *Registry {
	return &Registry{st: st, replica: replica, log: log, cache: map[int64]*rules.Compiled{}}
}

// Get returns compiled version v, loading it from the database once.
func (r *Registry) Get(ctx context.Context, v int64) (*rules.Compiled, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.cache[v]; ok {
		return c, nil
	}
	row, err := r.st.GetRuleSet(ctx, v)
	if err != nil {
		return nil, err
	}
	rs, err := rules.Parse([]byte(row.Body))
	if err != nil {
		return nil, err
	}
	c, err := rules.Compile(v, rs)
	if err != nil {
		return nil, err
	}
	if len(r.cache) >= 256 { // keep memory bounded; versions reload on demand
		for k := range r.cache {
			if a := r.cur.Load(); a == nil || a.c.Version != k {
				delete(r.cache, k)
			}
		}
	}
	r.cache[v] = c
	return c, nil
}

// Active returns the current compiled version, or nil before the first publish.
func (r *Registry) Active() (*rules.Compiled, int64) {
	a := r.cur.Load()
	if a == nil {
		return nil, 0
	}
	return a.c, a.epoch
}

// Refresh loads the active version if its epoch moved forward. Epochs only
// increase, so a replica never goes back to an older publish.
func (r *Registry) Refresh(ctx context.Context) error {
	v, epoch, err := r.st.Active(ctx)
	if err != nil {
		return err
	}
	cur := r.cur.Load()
	if v != 0 && (cur == nil || epoch > cur.epoch) {
		c, err := r.Get(ctx, v)
		if err != nil {
			return err
		}
		r.cur.Store(&active{c: c, epoch: epoch})
		r.log.Info("rule set activated", "version", v, "epoch", epoch)
	}
	cur = r.cur.Load()
	if cur != nil {
		return r.st.Heartbeat(ctx, r.replica, cur.c.Version, cur.epoch)
	}
	return r.st.Heartbeat(ctx, r.replica, 0, 0)
}

// Watch keeps the replica current: it LISTENs for publish notifications and
// also polls every second, so a missed notification (e.g. a dropped
// connection) delays a switch by at most a second.
func (r *Registry) Watch(ctx context.Context) {
	for ctx.Err() == nil {
		conn, err := r.st.Pool.Acquire(ctx)
		if err != nil {
			time.Sleep(time.Second)
			continue
		}
		if _, err := conn.Exec(ctx, "LISTEN rule_set_published"); err != nil {
			conn.Release()
			time.Sleep(time.Second)
			continue
		}
		for ctx.Err() == nil {
			if err := r.Refresh(ctx); err != nil && ctx.Err() == nil {
				r.log.Warn("refresh failed", "err", err)
			}
			wctx, cancel := context.WithTimeout(ctx, time.Second)
			_, err := conn.Conn().WaitForNotification(wctx)
			cancel()
			if err != nil && wctx.Err() == nil && ctx.Err() == nil {
				break // connection problem: reconnect
			}
		}
		conn.Release()
	}
}

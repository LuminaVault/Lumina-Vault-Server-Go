package backup

import (
	"context"
	"hash/fnv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const unlockTimeout = time.Second

// lockKey namespaces the key so it can't collide with other advisory locks.
func lockKey(tenant uuid.UUID) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("drive-backup:"))
	_, _ = h.Write(tenant[:])
	return int64(h.Sum64()) //nolint:gosec // a hash; wrapping is fine
}

// tryLock takes tenant's advisory lock on a pool connection of its own, held
// until unlock. ok is false when another run has it.
func tryLock(ctx context.Context, pool *pgxpool.Pool, tenant uuid.UUID) (unlock func(), ok bool, err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	key := lockKey(tenant)
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&ok); err != nil {
		discard(conn) // it may hold the lock
		return nil, false, err
	}
	if !ok {
		conn.Release()
		return nil, false, nil
	}
	return func() {
		// Not the job's context, which may have ended.
		ctx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
		defer cancel()
		var released bool
		if err := conn.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", key).Scan(&released); err != nil || !released {
			discard(conn)
			return
		}
		conn.Release()
	}, true, nil
}

// discard closes conn, so that a lock it may still hold ends with its session
// and does not go back to the pool.
func discard(conn *pgxpool.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
	defer cancel()
	_ = conn.Conn().Close(ctx)
	conn.Release()
}

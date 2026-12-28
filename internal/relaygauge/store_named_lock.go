package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"sync"
	"time"
)

type storeNamedLock struct {
	owner        *store
	freeSlot     func()
	conn         *sql.Conn
	connectionID uint64
	name         string

	once   sync.Once
	writes sync.Mutex
}

// Each lock uses a dedicated MySQL session. Blocking here leaves the work
// connection free, and locks for other operations on this process are distinct.
func (s *store) namedLock(ctx context.Context, scope, key string, wait bool) (*storeNamedLock, error) {
	conn, freeSlot, err := s.borrow(ctx, s.db, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		if freeSlot != nil {
			freeSlot()
		}
	}()
	if err := s.checkWorkbenchSession(ctx, conn, nil); err != nil {
		discardConnection(conn)
		return nil, err
	}
	digest := sha256.Sum256([]byte(s.target.Database + "\x00" + scope + "\x00" + key))
	name := fmt.Sprintf("relaygauge:%x", digest[:24])
	timeout := 0
	if wait {
		timeout = 1
	}
	for {
		var acquired sql.NullInt64
		var connectionID uint64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?), CONNECTION_ID()", name, timeout).Scan(&acquired, &connectionID); err != nil {
			discardConnection(conn)
			return nil, err
		}
		if !acquired.Valid {
			discardConnection(conn)
			return nil, errStoreUnavailable
		}
		if acquired.Int64 == 1 {
			lock := &storeNamedLock{
				owner: s, freeSlot: freeSlot, conn: conn, connectionID: connectionID,
				name: name,
			}
			freeSlot = nil // now owned by lock.release
			if err := lock.checkSession(ctx); err != nil {
				lock.release()
				return nil, err
			}
			return lock, nil
		}
		if !wait {
			return nil, conn.Close()
		}
	}
}

// Only call on acquisition or under writes, before opening a transaction.
func (lock *storeNamedLock) checkSession(ctx context.Context) error {
	var owned bool
	err := lock.conn.QueryRowContext(ctx, `SELECT COALESCE(IS_USED_LOCK(?) = CONNECTION_ID(), 0)`, lock.name).Scan(&owned)
	if err != nil || !owned {
		return errStoreUnavailable
	}
	return nil
}

func (lock *storeNamedLock) release() {
	lock.once.Do(func() {
		defer lock.freeSlot()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := releaseLock(ctx, lock.conn, lock.name); err != nil {
			discardConnection(lock.conn)
			return
		}
		_ = lock.conn.Close()
	})
}

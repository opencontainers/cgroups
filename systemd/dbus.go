package systemd

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	systemdDbus "github.com/coreos/go-systemd/v22/dbus"
	dbus "github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

var (
	dbusC        *systemdDbus.Conn
	dbusMu       sync.RWMutex
	dbusInited   bool
	dbusRootless bool
)

type dbusConnManager struct{}

// newDbusConnManager initializes systemd dbus connection manager.
func newDbusConnManager(rootless bool) *dbusConnManager {
	dbusMu.Lock()
	defer dbusMu.Unlock()
	if dbusInited && rootless != dbusRootless {
		panic("can't have both root and rootless dbus")
	}
	dbusInited = true
	dbusRootless = rootless
	return &dbusConnManager{}
}

// getConnection lazily initializes and returns systemd dbus connection.
// The ctx only limits the time to establish a new connection; the connection
// returned is shared, and it stays open after ctx is done.
func (d *dbusConnManager) getConnection(ctx context.Context) (*systemdDbus.Conn, error) {
	// In the case where dbusC != nil
	// Use the read lock the first time to ensure
	// that Conn can be acquired at the same time.
	dbusMu.RLock()
	if conn := dbusC; conn != nil {
		dbusMu.RUnlock()
		return conn, nil
	}
	dbusMu.RUnlock()

	// In the case where dbusC == nil
	// Use write lock to ensure that only one
	// will be created
	dbusMu.Lock()
	defer dbusMu.Unlock()
	if conn := dbusC; conn != nil {
		return conn, nil
	}

	// Waiting for the lock might have taken a while.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("failed to connect to dbus: %w", err)
	}

	conn, err := d.newConnection(ctx)
	if err != nil {
		// When dbus-user-session is not installed, we can't detect whether we should try to connect to user dbus or system dbus, so d.dbusRootless is set to false.
		// This may fail with a cryptic error "read unix @->/run/systemd/private: read: connection reset by peer: unknown."
		// https://github.com/moby/moby/issues/42793
		return nil, fmt.Errorf("failed to connect to dbus (hint: for rootless containers, maybe you need to install dbus-user-session package, see https://github.com/opencontainers/runc/blob/master/docs/cgroup-v2.md): %w", err)
	}
	dbusC = conn
	return conn, nil
}

// newConnection establishes a new systemd dbus connection. The ctx only limits
// the time to do so; the connection returned stays open after ctx is done.
func (d *dbusConnManager) newConnection(ctx context.Context) (*systemdDbus.Conn, error) {
	// A dbus connection is closed once the context it was created with is
	// done, so use a separate context, which is only canceled if ctx is
	// done before the connection is established.
	connCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)

	conn, err := d.connect(connCtx)
	if !stop() {
		// The ctx is done, so conn (if any) is closed or is about to be.
		if conn != nil {
			conn.Close()
		}
		// Return the context error, rather than whatever error
		// was caused by closing the connection.
		return nil, ctx.Err()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	return conn, nil
}

// connect establishes a new systemd dbus connection, retrying on EAGAIN.
// The connection returned is closed when ctx is done.
func (d *dbusConnManager) connect(ctx context.Context) (*systemdDbus.Conn, error) {
	newDbusConn := func() (*systemdDbus.Conn, error) {
		if dbusRootless {
			return newUserSystemdDbus(ctx)
		}
		return systemdDbus.NewWithContext(ctx)
	}

	var err error
	for retry := range 7 {
		var conn *systemdDbus.Conn
		conn, err = newDbusConn()
		if !errors.Is(err, unix.EAGAIN) {
			return conn, err
		}
		// Exponential backoff (100ms * 2^attempt + ~12.5% jitter).
		// At most we would expect 15 seconds of delay with 7 attempts.
		delay := 100 * time.Millisecond << retry
		delay += rand.N(delay/8 + 1)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("dbus connection failed after several retries: %w", err)
}

// resetConnection resets the connection to its initial state
// (so it can be reconnected if necessary).
func (d *dbusConnManager) resetConnection(conn *systemdDbus.Conn) {
	dbusMu.Lock()
	defer dbusMu.Unlock()
	if dbusC != nil && dbusC == conn {
		dbusC.Close()
		dbusC = nil
	}
}

// dbusTimeout is the maximum time to wait for a systemd D-Bus operation
// to complete. If systemd is hung, a D-Bus call without a deadline never
// returns, and some of go-systemd's methods hold internal locks while
// waiting for the reply, blocking all other users of the connection.
const dbusTimeout = 30 * time.Second

// dbusCleanupTimeout is the maximum time to wait for a best-effort cleanup
// after a failed operation. It is short since the operation might have failed
// because systemd is hung, in which case the cleanup won't succeed either.
const dbusCleanupTimeout = 5 * time.Second

// retryOnDisconnect calls op, and if the error it returns is about closed dbus
// connection, the connection is re-established and the op is retried. This helps
// with the situation when dbus is restarted and we have a stale connection.
//
// The ctx limits the time to (re-)establish the connection. The op should use
// the same ctx for D-Bus calls, so there are no more retries once it is done.
func (d *dbusConnManager) retryOnDisconnect(ctx context.Context, op func(*systemdDbus.Conn) error) error {
	for {
		conn, err := d.getConnection(ctx)
		if err != nil {
			return err
		}
		err = op(conn)
		if err == nil {
			return nil
		}
		if !errors.Is(err, dbus.ErrClosed) {
			return err
		}
		d.resetConnection(conn)
	}
}

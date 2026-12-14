package systemd

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestParallelConnection(t *testing.T) {
	if !IsRunningSystemd() {
		t.Skip("Test requires systemd.")
	}
	if _, ok := os.LookupEnv("CGROUPS_ALLOW_UNSAFE_TESTS"); !ok {
		t.Skip("skipping unsafe test (can kill your desktop session); " +
			"set CGROUPS_ALLOW_UNSAFE_TESTS=true to enable")
	}
	var dms []*dbusConnManager
	for range 600 {
		dms = append(dms, newDbusConnManager(os.Geteuid() != 0))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		doneWg  sync.WaitGroup
		startCh = make(chan struct{})
		errCh   = make(chan error, 1)
	)
	for _, dm := range dms {
		doneWg.Go(func() {
			select {
			case <-ctx.Done():
				return
			case <-startCh:
				_, err := dm.newConnection(ctx)
				if err != nil {
					// Only bother trying to send the first error.
					select {
					case errCh <- err:
					default:
					}
					cancel()
				}
			}
		})
	}
	close(startCh) // trigger all connection attempts
	doneWg.Wait()

	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}

// TestConnectionTimeout checks that connecting to a hung dbus daemon
// (the one that accepts connections but never replies) does not hang.
func TestConnectionTimeout(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "bus")
	// Connections are accepted by the kernel, up to the listen backlog.
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+sock)
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+sock)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	dm := newDbusConnManager(os.Geteuid() != 0)
	errCh := make(chan error, 1)
	go func() {
		_, err := dm.newConnection(ctx)
		errCh <- err
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want context.DeadlineExceeded, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("newConnection hangs")
	}
}

// TestConnectionOutlivesContext checks that a connection is still
// usable after the context used to establish it is done.
func TestConnectionOutlivesContext(t *testing.T) {
	if !IsRunningSystemd() {
		t.Skip("Test requires systemd.")
	}
	dm := newDbusConnManager(os.Geteuid() != 0)
	ctx, cancel := context.WithTimeout(t.Context(), dbusTimeout)
	defer cancel()
	conn, err := dm.newConnection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	cancel()
	// If the connection was tied to ctx, it would be closed asynchronously.
	time.Sleep(100 * time.Millisecond)

	if _, err := conn.GetManagerPropertyContext(t.Context(), "Version"); err != nil {
		t.Fatalf("connection is not usable after context is done: %v", err)
	}
}

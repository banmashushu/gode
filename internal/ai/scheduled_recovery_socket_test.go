package ai

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gode/internal/ipc"
)

func TestRecoverInterruptedRunUnlinksAbandonedToolSocket(t *testing.T) {
	s := NewScheduledStore(t.TempDir(), t.TempDir())
	id := NewSessionID()
	path := ipc.SocketPath(filepath.Join(s.dir, "tools", id))
	addr := &net.UnixAddr{Net: "unix", Name: path}
	l, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	_ = l.Close()
	t.Cleanup(func() { _ = os.Remove(path) })
	err = s.update(func(st *scheduleState) (bool, error) {
		st.Runs = append(st.Runs, ScheduledRun{ID: id, TaskID: "test", Status: RunRunning})
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ok, err := s.AcquireRunner(time.Now())
	if !ok || err != nil {
		t.Fatalf("recover: %v %v", ok, err)
	}
	defer s.ReleaseRunner()
	_, runs, err := s.Snapshot()
	if err != nil || len(runs) != 1 || runs[0].Status != RunInterrupted || runs[0].Error != "" {
		t.Fatalf("interrupted run: %+v %v", runs, err)
	}
	if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("endpoint was not recovered: %v", err)
	}
	reopened, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatalf("rebind recovered endpoint: %v", err)
	}
	_ = reopened.Close()
}

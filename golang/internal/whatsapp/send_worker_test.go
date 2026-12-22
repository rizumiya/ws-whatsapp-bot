package whatsapp

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang-whatsapp-bot/internal/database"
)

type memoryStore struct {
	mu   sync.Mutex
	rows []memoryRow
}

type memoryRow struct {
	msg          database.QueuedMessage
	status, note string
}

func (s *memoryStore) Recover() error { return nil }
func (s *memoryStore) PendingSessions() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, r := range s.rows {
		if r.status == "PENDING" && !slices.Contains(ids, r.msg.SessionID) {
			ids = append(ids, r.msg.SessionID)
		}
	}
	return ids, nil
}
func (s *memoryStore) Claim(id string) (*database.QueuedMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rows {
		if s.rows[i].msg.SessionID == id && s.rows[i].status == "PENDING" {
			s.rows[i].status = "SENDING"
			m := s.rows[i].msg
			return &m, nil
		}
	}
	return nil, nil
}
func (s *memoryStore) SetStatus(id int64, status, note string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[id].status, s.rows[id].note = status, note
	return nil
}
func (s *memoryStore) count(status string) (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rows {
		if r.status == status {
			n++
		}
	}
	return
}

func newMemoryStore(session string, n int) *memoryStore {
	s := &memoryStore{}
	for i := range n {
		s.rows = append(s.rows, memoryRow{msg: database.QueuedMessage{ID: int64(i), SessionID: session, MessageID: fmt.Sprint(i)}, status: "PENDING"})
	}
	return s
}

func TestSendWorkerKeepsOrderAndPauses(t *testing.T) {
	const pause = 60 * time.Millisecond
	var mu sync.Mutex
	var order []string
	var times []time.Time
	w := &SendWorker{
		Store: newMemoryStore("a", 5), Ready: func(string) bool { return true },
		Send: func(m database.QueuedMessage) error {
			time.Sleep(20 * time.Millisecond) // the pause counts from the end of a send
			mu.Lock()
			defer mu.Unlock()
			order, times = append(order, m.MessageID), append(times, time.Now())
			return nil
		},
		MinDelay: pause, MaxDelay: 2 * pause, Poll: 5 * time.Millisecond,
	}
	w.Start()
	waitFor(t, "all messages", 5*time.Second, func() bool { return w.Store.(*memoryStore).count("SENT") == 5 })
	w.Stop(time.Second)
	if !slices.Equal(order, []string{"0", "1", "2", "3", "4"}) {
		t.Errorf("order %v", order)
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < pause {
			t.Errorf("only %v between messages %d and %d", gap, i-1, i)
		}
	}
}

func TestSendWorkerFailuresAndDisconnects(t *testing.T) {
	store := newMemoryStore("a", 3)
	var ready atomic.Bool
	var attempts sync.Map
	w := &SendWorker{
		Store: store, Ready: func(string) bool { return ready.Load() },
		Send: func(m database.QueuedMessage) error {
			n, _ := attempts.LoadOrStore(m.ID, new(atomic.Int32))
			first := n.(*atomic.Int32).Add(1) == 1
			if m.ID == 0 && first {
				return ErrNotSent
			}
			if m.ID == 1 {
				return errors.New("rejected")
			}
			return nil
		},
		MinDelay: time.Millisecond, Poll: 5 * time.Millisecond,
	}
	w.Start()
	time.Sleep(50 * time.Millisecond)
	if store.count("PENDING") != 3 {
		t.Fatal("sent while the session was disconnected")
	}
	ready.Store(true)
	waitFor(t, "queue to finish", 5*time.Second, func() bool { return store.count("SENT") == 2 && store.count("FAILED") == 1 })
	w.Stop(time.Second)
	if store.rows[1].note != "rejected" {
		t.Errorf("error text %q", store.rows[1].note)
	}
	for id, want := range map[int64]int32{0: 2, 1: 1, 2: 1} {
		if n, _ := attempts.Load(id); n.(*atomic.Int32).Load() != want {
			t.Errorf("message %d tried %d times, want %d", id, n.(*atomic.Int32).Load(), want)
		}
	}
}

func TestSendWorkerSessionsDoNotBlockEachOther(t *testing.T) {
	store := newMemoryStore("slow", 1)
	store.rows = append(store.rows, memoryRow{msg: database.QueuedMessage{ID: 1, SessionID: "fast"}, status: "PENDING"})
	release := make(chan struct{})
	w := &SendWorker{
		Store: store, Ready: func(string) bool { return true },
		Send: func(m database.QueuedMessage) error {
			if m.SessionID == "slow" {
				<-release
			}
			return nil
		},
		Poll: 5 * time.Millisecond,
	}
	w.Start()
	waitFor(t, "the fast session", 5*time.Second, func() bool { return store.count("SENT") == 1 })
	close(release)
	w.Stop(time.Second)
	if store.count("SENT") != 2 {
		t.Error("Stop did not wait for the message being sent")
	}
}

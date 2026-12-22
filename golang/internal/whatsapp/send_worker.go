package whatsapp

import (
	"errors"
	"log"
	"math/rand/v2"
	"sync"
	"time"

	"golang-whatsapp-bot/internal/database"
)

// ErrNotSent tells the send worker that the connection was lost before anything was sent,
// so the message can safely wait for the session to come back.
var ErrNotSent = errors.New("session disconnected before sending")

type sendStore interface {
	Recover() error
	PendingSessions() ([]string, error)
	Claim(sessionID string) (*database.QueuedMessage, error)
	SetStatus(id int64, status, errText string) error
}

// SendWorker sends queued messages one at a time per session with a random pause between
// them, because fast and regular bulk sending gets numbers banned.
type SendWorker struct {
	Store              sendStore
	Ready              func(sessionID string) bool
	Send               func(database.QueuedMessage) error
	MinDelay, MaxDelay time.Duration
	Poll               time.Duration

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	mu       sync.Mutex
	busy     map[string]bool
	nextAt   map[string]time.Time
}

func (w *SendWorker) Start() {
	w.stop = make(chan struct{})
	w.busy = make(map[string]bool)
	w.nextAt = make(map[string]time.Time)
	if err := w.Store.Recover(); err != nil {
		log.Printf("Failed to recover send queue: %v", err)
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		ticker := time.NewTicker(w.Poll)
		defer ticker.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-ticker.C:
				w.tick()
			}
		}
	}()
}

// Stop waits up to timeout for messages being sent. Pending messages stay queued.
func (w *SendWorker) Stop(timeout time.Duration) {
	w.stopOnce.Do(func() { close(w.stop) })
	done := make(chan struct{})
	go func() { w.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (w *SendWorker) tick() {
	sessions, err := w.Store.PendingSessions()
	if err != nil {
		log.Printf("Failed to read send queue: %v", err)
		return
	}
	for _, id := range sessions {
		w.mu.Lock()
		skip := w.busy[id] || time.Now().Before(w.nextAt[id])
		if !skip {
			w.busy[id] = true
		}
		w.mu.Unlock()
		if skip {
			continue
		}
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			sent := w.Ready(id) && w.sendNext(id)
			w.mu.Lock()
			delete(w.busy, id)
			if sent {
				w.nextAt[id] = time.Now().Add(w.delay())
			}
			w.mu.Unlock()
		}()
	}
}

func (w *SendWorker) delay() time.Duration {
	if w.MaxDelay <= w.MinDelay {
		return w.MinDelay
	}
	return w.MinDelay + rand.N(w.MaxDelay-w.MinDelay)
}

// sendNext reports whether it took a message, which starts the pause.
func (w *SendWorker) sendNext(sessionID string) bool {
	msg, err := w.Store.Claim(sessionID)
	if err != nil {
		log.Printf("Failed to claim queued message for session %s: %v", sessionID, err)
		return false
	}
	if msg == nil {
		return false
	}

	status, errText := "SENT", ""
	if err := w.Send(*msg); errors.Is(err, ErrNotSent) {
		status = "PENDING"
	} else if err != nil {
		status, errText = "FAILED", err.Error()
		log.Printf("Queued message %d for session %s failed: %v", msg.ID, sessionID, err)
	}
	if err := w.Store.SetStatus(msg.ID, status, errText); err != nil {
		log.Printf("Failed to update queued message %d: %v", msg.ID, err)
	}
	return true
}

package database

import (
	"errors"
	"log"
	"sort"
	"time"

	"github.com/lib/pq"
)

// webhook_queue holds events until the receiver accepts them, so they survive restarts.
// payload is TEXT because JSONB rejects the \u0000 escape that message text may contain.
const webhookQueueSchema = `
	CREATE TABLE IF NOT EXISTS webhook_queue (
		id BIGSERIAL PRIMARY KEY,
		session_id VARCHAR(64) NOT NULL REFERENCES api_sessions(session_id) ON DELETE CASCADE,
		event_type VARCHAR(50) NOT NULL,
		payload TEXT NOT NULL,
		attempts INT NOT NULL DEFAULT 0,
		next_attempt_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
		created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_webhook_queue_due ON webhook_queue(session_id, next_attempt_at);
`

type QueuedWebhook struct {
	ID        int64
	SessionID string
	EventType string
	Payload   []byte
	Attempts  int // includes the current attempt
	Age       time.Duration
}

// EnqueueWebhook stores an event, retrying briefly if the database is unavailable.
func EnqueueWebhook(sessionID, eventType string, payload []byte) error {
	var err error
	for _, wait := range []time.Duration{0, 200 * time.Millisecond, time.Second} {
		time.Sleep(wait)
		_, err = DB.Exec(`INSERT INTO webhook_queue (session_id, event_type, payload) VALUES ($1, $2, $3)`,
			sessionID, eventType, string(payload))
		var pqErr *pq.Error
		if err == nil || errors.As(err, &pqErr) && pqErr.Code == "23503" { // session was deleted
			return err
		}
	}
	return err
}

// DueWebhookSessions lists the sessions that have events ready to be sent.
func DueWebhookSessions() ([]string, error) {
	rows, err := DB.Query(`SELECT DISTINCT session_id FROM webhook_queue WHERE next_attempt_at <= NOW()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ClaimWebhooks reserves up to limit due events of a session. If the process dies before
// finishing one, it becomes due again once the lease ends.
func ClaimWebhooks(sessionID string, limit int, lease time.Duration) ([]QueuedWebhook, error) {
	rows, err := DB.Query(`UPDATE webhook_queue
		SET attempts = attempts + 1, next_attempt_at = NOW() + $3 * INTERVAL '1 second'
		WHERE id IN (
			SELECT id FROM webhook_queue WHERE session_id = $1 AND next_attempt_at <= NOW()
			ORDER BY next_attempt_at, id LIMIT $2 FOR UPDATE SKIP LOCKED)
		RETURNING id, event_type, payload, attempts, EXTRACT(EPOCH FROM NOW() - created_at)::float8`,
		sessionID, limit, lease.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []QueuedWebhook
	for rows.Next() {
		ev := QueuedWebhook{SessionID: sessionID}
		var age float64
		if err := rows.Scan(&ev.ID, &ev.EventType, &ev.Payload, &ev.Attempts, &age); err != nil {
			return nil, err
		}
		ev.Age = time.Duration(age * float64(time.Second))
		events = append(events, ev)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].ID < events[j].ID })
	return events, rows.Err()
}

func RetryWebhookAfter(id int64, delay time.Duration) {
	if _, err := DB.Exec(`UPDATE webhook_queue SET next_attempt_at = NOW() + $2 * INTERVAL '1 second' WHERE id = $1`,
		id, delay.Seconds()); err != nil {
		log.Printf("Failed to reschedule webhook %d: %v", id, err)
	}
}

func DeleteWebhook(id int64) {
	if _, err := DB.Exec(`DELETE FROM webhook_queue WHERE id = $1`, id); err != nil {
		log.Printf("Failed to remove webhook %d from queue: %v", id, err)
	}
}

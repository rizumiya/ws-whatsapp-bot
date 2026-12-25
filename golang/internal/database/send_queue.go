package database

import (
	"database/sql"
	"errors"
	"time"

	"github.com/lib/pq"
)

const sendQueueSchema = `
	CREATE TABLE IF NOT EXISTS send_queue (
		id BIGSERIAL PRIMARY KEY,
		session_id VARCHAR(64) NOT NULL REFERENCES api_sessions(session_id) ON DELETE CASCADE,
		batch_id VARCHAR(32) NOT NULL,
		message_id VARCHAR(255) NOT NULL,
		recipient VARCHAR(255) NOT NULL,
		payload TEXT NOT NULL,
		status VARCHAR(20) NOT NULL DEFAULT 'PENDING',
		error TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_send_queue_pending ON send_queue(session_id, id) WHERE status = 'PENDING';
	CREATE INDEX IF NOT EXISTS idx_send_queue_batch ON send_queue(session_id, batch_id);
	ALTER TABLE send_queue ADD COLUMN IF NOT EXISTS fingerprint VARCHAR(64) NOT NULL DEFAULT '';
	CREATE UNIQUE INDEX IF NOT EXISTS uq_send_queue_client_id ON send_queue(session_id, message_id) WHERE fingerprint <> '';
`

// Messages that could not be sent for this long, for example because the session was
// logged out, are dropped: arriving days late does more harm than not arriving.
const sendQueueMaxAge = "48 hours"

type QueuedMessage struct {
	ID        int64
	SessionID string
	MessageID string
	Recipient string
	Payload   []byte

	// Hash of the content if the caller chose MessageID, otherwise empty.
	Fingerprint string
}

// ErrDuplicateMessage means that a message ID chosen by the caller is already in use.
var ErrDuplicateMessage = errors.New("message ID already used")

type SendBatch struct {
	BatchID   string    `json:"batchId"`
	CreatedAt time.Time `json:"createdAt"`
	Total     int       `json:"total"`
	Pending   int       `json:"pending"` // includes the one being sent
	Sent      int       `json:"sent"`
	Failed    int       `json:"failed"`
	Cancelled int       `json:"cancelled"`
}

type SendBatchMessage struct {
	To        string    `json:"to"`
	MessageID string    `json:"messageId"`
	Status    string    `json:"status"`
	Error     string    `json:"error,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// SendQueue is the PostgreSQL implementation used by the send worker.
type SendQueue struct{}

// EnqueueMessages stores a batch, keeping the given order.
func EnqueueMessages(sessionID, batchID string, messages []QueuedMessage) error {
	ids, recipients, payloads, prints := make([]string, len(messages)), make([]string, len(messages)), make([]string, len(messages)), make([]string, len(messages))
	for i, m := range messages {
		ids[i], recipients[i], payloads[i], prints[i] = m.MessageID, m.Recipient, string(m.Payload), m.Fingerprint
	}
	_, err := DB.Exec(`INSERT INTO send_queue (session_id, batch_id, message_id, recipient, payload, fingerprint)
		SELECT $1, $2, t.m, t.r, t.p, t.f
		FROM unnest($3::text[], $4::text[], $5::text[], $6::text[]) WITH ORDINALITY AS t(m, r, p, f, n) ORDER BY t.n`,
		sessionID, batchID, pq.Array(ids), pq.Array(recipients), pq.Array(payloads), pq.Array(prints))
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return ErrDuplicateMessage
	}
	return err
}

// ClientMessage is a message whose ID was chosen by the caller. Messages sent directly are
// kept in send_queue too, with an empty batch ID and without their content, so that one
// index makes IDs unique per session. They are forgotten after 7 days like the rest.
type ClientMessage struct {
	MessageID, BatchID, Recipient, Status, Error, Fingerprint string
}

// FindClientMessages returns the known messages among ids.
func FindClientMessages(sessionID string, ids []string) (map[string]ClientMessage, error) {
	rows, err := DB.Query(`SELECT message_id, batch_id, recipient, status, error, fingerprint FROM send_queue
		WHERE session_id = $1 AND message_id = ANY($2) AND fingerprint <> ''`, sessionID, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make(map[string]ClientMessage)
	for rows.Next() {
		var m ClientMessage
		if err := rows.Scan(&m.MessageID, &m.BatchID, &m.Recipient, &m.Status, &m.Error, &m.Fingerprint); err != nil {
			return nil, err
		}
		found[m.MessageID] = m
	}
	return found, rows.Err()
}

// ReserveMessage records a direct message before it is sent and returns its row ID.
// It returns ErrDuplicateMessage if the message ID is taken.
func ReserveMessage(sessionID, messageID, recipient, fingerprint string) (id int64, err error) {
	err = DB.QueryRow(`INSERT INTO send_queue (session_id, batch_id, message_id, recipient, payload, status, fingerprint)
		VALUES ($1, '', $2, $3, '', 'SENDING', $4) ON CONFLICT DO NOTHING RETURNING id`,
		sessionID, messageID, recipient, fingerprint).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrDuplicateMessage
	}
	return
}

// ReleaseMessage forgets a reserved message that was certainly not sent.
func ReleaseMessage(id int64) error {
	_, err := DB.Exec(`DELETE FROM send_queue WHERE id = $1`, id)
	return err
}

func CountPendingMessages(sessionID string) (int, error) {
	var n int
	err := DB.QueryRow(`SELECT COUNT(*) FROM send_queue WHERE session_id = $1 AND status = 'PENDING'`, sessionID).Scan(&n)
	return n, err
}

// Recover closes messages that were being sent when the server died. They may have been
// delivered, so sending them again could reach the recipient twice.
func (SendQueue) Recover() error {
	_, err := DB.Exec(`UPDATE send_queue SET status = 'FAILED', updated_at = NOW(),
		error = 'server stopped while sending, the message may have been delivered' WHERE status = 'SENDING'`)
	return err
}

func (SendQueue) PendingSessions() ([]string, error) {
	rows, err := DB.Query(`SELECT DISTINCT session_id FROM send_queue WHERE status = 'PENDING'`)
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

// Claim takes the oldest pending message of a session, or returns nil if there is none.
func (SendQueue) Claim(sessionID string) (*QueuedMessage, error) {
	if _, err := DB.Exec(`UPDATE send_queue SET status = 'FAILED', error = 'expired before it could be sent', updated_at = NOW()
		WHERE session_id = $1 AND status = 'PENDING' AND created_at < NOW() - INTERVAL '`+sendQueueMaxAge+`'`, sessionID); err != nil {
		return nil, err
	}
	m := QueuedMessage{SessionID: sessionID}
	err := DB.QueryRow(`UPDATE send_queue SET status = 'SENDING', updated_at = NOW()
		WHERE id = (SELECT id FROM send_queue WHERE session_id = $1 AND status = 'PENDING'
			ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id, message_id, recipient, payload`, sessionID).Scan(&m.ID, &m.MessageID, &m.Recipient, &m.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return &m, nil
}

// SetStatus moves a claimed message to SENT, FAILED or back to PENDING.
func (SendQueue) SetStatus(id int64, status, errText string) error {
	_, err := DB.Exec(`UPDATE send_queue SET status = $2, error = $3, updated_at = NOW() WHERE id = $1`, id, status, errText)
	return err
}

// ListSendBatches returns the newest batches of a session, or only batchID if it is not empty.
func ListSendBatches(sessionID, batchID string) ([]SendBatch, error) {
	rows, err := DB.Query(`SELECT batch_id, MIN(created_at), COUNT(*),
			COUNT(*) FILTER (WHERE status IN ('PENDING', 'SENDING')),
			COUNT(*) FILTER (WHERE status = 'SENT'),
			COUNT(*) FILTER (WHERE status = 'FAILED'),
			COUNT(*) FILTER (WHERE status = 'CANCELLED')
		FROM send_queue WHERE session_id = $1 AND batch_id <> '' AND ($2::text = '' OR batch_id = $2::text)
		GROUP BY batch_id ORDER BY MIN(id) DESC LIMIT 100`, sessionID, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	batches := make([]SendBatch, 0)
	for rows.Next() {
		var b SendBatch
		if err := rows.Scan(&b.BatchID, &b.CreatedAt, &b.Total, &b.Pending, &b.Sent, &b.Failed, &b.Cancelled); err != nil {
			return nil, err
		}
		batches = append(batches, b)
	}
	return batches, rows.Err()
}

func ListBatchMessages(sessionID, batchID string) ([]SendBatchMessage, error) {
	rows, err := DB.Query(`SELECT recipient, message_id, status, error, updated_at FROM send_queue
		WHERE session_id = $1 AND batch_id = $2 ORDER BY id`, sessionID, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := make([]SendBatchMessage, 0)
	for rows.Next() {
		var m SendBatchMessage
		if err := rows.Scan(&m.To, &m.MessageID, &m.Status, &m.Error, &m.UpdatedAt); err != nil {
			return nil, err
		}
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

// CancelBatch cancels what has not been sent yet and returns how many messages that was.
func CancelBatch(sessionID, batchID string) (int, error) {
	res, err := DB.Exec(`UPDATE send_queue SET status = 'CANCELLED', updated_at = NOW()
		WHERE session_id = $1 AND batch_id = $2 AND status = 'PENDING'`, sessionID, batchID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

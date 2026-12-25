package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	_ "github.com/lib/pq"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang-whatsapp-bot/config"
)

var (
	DB             *sql.DB
	WhatsmeowStore *sqlstore.Container

	webhookCache sync.Map // sessionID -> webhookCacheEntry
)

const webhookCacheTTL = 30 * time.Second

type webhookCacheEntry struct {
	events    string
	url       string
	expiresAt time.Time
}

func InitDB(cfg *config.Config) {
	dsn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		cfg.DBHost, cfg.DBPort, cfg.DBUser, cfg.DBPassword, cfg.DBName)

	var err error
	DB, err = sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}

	// PostgreSQL allows 100 connections by default and may be shared with other apps.
	DB.SetMaxOpenConns(20)
	DB.SetMaxIdleConns(5)
	DB.SetConnMaxIdleTime(5 * time.Minute)

	if err = DB.Ping(); err != nil {
		log.Fatalf("Failed to ping database: %v", err)
	}

	// Create table for our internal sessions
	createTableQuery := `
	CREATE TABLE IF NOT EXISTS api_sessions (
		session_id VARCHAR(64) PRIMARY KEY,
		api_key VARCHAR(128) NOT NULL,
		webhook_url TEXT,
		status VARCHAR(32) DEFAULT 'IDLE',
		jid VARCHAR(128) DEFAULT '',
		phone_number VARCHAR(30) DEFAULT '',
		created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP
	);
	ALTER TABLE api_sessions ADD COLUMN IF NOT EXISTS phone_number VARCHAR(30) DEFAULT '';
	ALTER TABLE api_sessions ADD COLUMN IF NOT EXISTS updated_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP;
	ALTER TABLE api_sessions ADD COLUMN IF NOT EXISTS webhook_events TEXT NOT NULL DEFAULT '';
	ALTER TABLE api_sessions ADD COLUMN IF NOT EXISTS status_reason VARCHAR(32) NOT NULL DEFAULT '';
	ALTER TABLE api_sessions ADD COLUMN IF NOT EXISTS status_changed_at TIMESTAMP WITH TIME ZONE;
	ALTER TABLE api_sessions ADD COLUMN IF NOT EXISTS retry_at TIMESTAMP WITH TIME ZONE;
	`
	_, err = DB.Exec(createTableQuery)
	if err != nil {
		log.Fatalf("Failed to create api_sessions table: %v", err)
	}

	logTables := `
	CREATE TABLE IF NOT EXISTS webhook_logs (
		id BIGSERIAL PRIMARY KEY,
		session_id VARCHAR(64) NOT NULL REFERENCES api_sessions(session_id) ON DELETE CASCADE,
		event_type VARCHAR(50) NOT NULL,
		payload JSONB NOT NULL,
		response_status INT NULL,
		retry_count INT DEFAULT 0,
		status VARCHAR(20) DEFAULT 'PENDING',
		created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_webhook_logs_session_id ON webhook_logs(session_id);
	CREATE INDEX IF NOT EXISTS idx_webhook_logs_created_at ON webhook_logs(created_at);
	CREATE TABLE IF NOT EXISTS message_logs (
		id BIGSERIAL PRIMARY KEY,
		session_id VARCHAR(64) NOT NULL REFERENCES api_sessions(session_id) ON DELETE CASCADE,
		message_id VARCHAR(255) NOT NULL,
		remote_jid VARCHAR(255) NOT NULL,
		from_me BOOLEAN NOT NULL,
		status VARCHAR(20) DEFAULT 'PENDING',
		created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
		CONSTRAINT uq_message_logs UNIQUE (session_id, message_id, remote_jid, from_me)
	);
	CREATE INDEX IF NOT EXISTS idx_message_logs_lookup ON message_logs(session_id, message_id);
	`
	if _, err = DB.Exec(logTables + webhookQueueSchema + sendQueueSchema); err != nil {
		log.Fatalf("Failed to create log tables: %v", err)
	}

	dbLog := waLog.Stdout("Database", "WARN", true)
	WhatsmeowStore = sqlstore.NewWithDB(DB, "postgres", dbLog)
	err = WhatsmeowStore.Upgrade(context.Background())
	if err != nil {
		log.Fatalf("Failed to upgrade whatsmeow database schema: %v", err)
	}

	log.Println("Database initialized successfully")
}

func GetSessionData(sessionID string) (apiKey string, webhookURL string, status string, jid string, err error) {
	var wh sql.NullString
	query := `SELECT api_key, webhook_url, status, jid FROM api_sessions WHERE session_id = $1`
	err = DB.QueryRow(query, sessionID).Scan(&apiKey, &wh, &status, &jid)
	if wh.Valid {
		webhookURL = wh.String
	}
	return
}

// GetWebhook returns the webhook URL of a session and the events it wants, separated by
// commas ("" means all). It uses a short-lived cache, so high-frequency events do not hit
// PostgreSQL on every dispatch.
func GetWebhook(sessionID string) (url, events string, err error) {
	if v, ok := webhookCache.Load(sessionID); ok {
		e := v.(webhookCacheEntry)
		if time.Now().Before(e.expiresAt) {
			return e.url, e.events, nil
		}
	}
	err = DB.QueryRow(`SELECT COALESCE(webhook_url, ''), webhook_events FROM api_sessions WHERE session_id = $1`, sessionID).Scan(&url, &events)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	} else if err != nil {
		return "", "", err
	}
	webhookCache.Store(sessionID, webhookCacheEntry{url: url, events: events, expiresAt: time.Now().Add(webhookCacheTTL)})
	return url, events, nil
}

func LogWebhook(sessionID, eventType string, payload []byte, status *int, retryCount int, state string) {
	var st interface{}
	if status != nil {
		st = *status
	}
	_, _ = DB.Exec(`INSERT INTO webhook_logs (session_id, event_type, payload, response_status, retry_count, status)
		VALUES ($1, $2, $3::jsonb, $4, $5, $6)`, sessionID, eventType, string(payload), st, retryCount, state)
}

func LogMessage(sessionID, messageID, remoteJID string, fromMe bool, status string) {
	_, _ = DB.Exec(`INSERT INTO message_logs (session_id, message_id, remote_jid, from_me, status)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, sessionID, messageID, remoteJID, fromMe, status)
}

// IsOwnMessage reports whether this session sent the message through the API.
func IsOwnMessage(sessionID, messageID string) bool {
	var own bool
	err := DB.QueryRow(`SELECT EXISTS (SELECT 1 FROM message_logs
		WHERE session_id = $1 AND message_id = $2 AND from_me)`, sessionID, messageID).Scan(&own)
	return err == nil && own
}

// UpdateMessageStatus only moves a message forward (SENT -> DELIVERED -> READ).
func UpdateMessageStatus(sessionID, messageID, status string) {
	_, _ = DB.Exec(`UPDATE message_logs SET status = $1::varchar
		WHERE session_id = $2 AND message_id = $3
		AND status <> 'READ' AND status <> $1::varchar`, status, sessionID, messageID)
}

func PruneOldLogs() {
	_, _ = DB.Exec(`DELETE FROM webhook_logs WHERE created_at < NOW() - INTERVAL '7 days'`)
	_, _ = DB.Exec(`DELETE FROM message_logs WHERE created_at < NOW() - INTERVAL '7 days'`)
	_, _ = DB.Exec(`DELETE FROM send_queue WHERE updated_at < NOW() - INTERVAL '7 days'`)
}

func SaveSessionData(sessionID, apiKey, webhookURL, status string) error {
	query := `
		INSERT INTO api_sessions (session_id, api_key, webhook_url, status, updated_at)
		VALUES ($1, $2, $3, $4, CURRENT_TIMESTAMP)
		ON CONFLICT (session_id) DO UPDATE SET
			api_key = EXCLUDED.api_key,
			webhook_url = EXCLUDED.webhook_url,
			status = EXCLUDED.status,
			updated_at = CURRENT_TIMESTAMP;
	`
	_, err := DB.Exec(query, sessionID, apiKey, webhookURL, status)
	webhookCache.Delete(sessionID)
	return err
}

func UpdateSessionAPIKey(sessionID, hashedAPIKey string) (bool, error) {
	res, err := DB.Exec(`UPDATE api_sessions SET api_key = $1, updated_at = CURRENT_TIMESTAMP WHERE session_id = $2`, hashedAPIKey, sessionID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// UpdateSessionWebhook sets the webhook URL of a session; an empty URL clears it.
func UpdateSessionWebhook(sessionID, webhookURL string) (bool, error) {
	res, err := DB.Exec(`UPDATE api_sessions SET webhook_url = NULLIF($1, ''), updated_at = CURRENT_TIMESTAMP WHERE session_id = $2`, webhookURL, sessionID)
	if err != nil {
		return false, err
	}
	webhookCache.Delete(sessionID)
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetWebhookEvents limits the events sent to the webhook; "" means all.
func SetWebhookEvents(sessionID, events string) error {
	_, err := DB.Exec(`UPDATE api_sessions SET webhook_events = $1, updated_at = CURRENT_TIMESTAMP WHERE session_id = $2`, events, sessionID)
	webhookCache.Delete(sessionID)
	return err
}

func UpdateSessionStatus(sessionID, status string) error {
	return SetSessionStatus(sessionID, status, "", nil)
}

// SetSessionStatus stores why a session has its status and when the server will try to
// connect again by itself, if it will.
func SetSessionStatus(sessionID, status, reason string, retryAt *time.Time) error {
	_, err := DB.Exec(`UPDATE api_sessions SET
		status_changed_at = CASE WHEN status IS DISTINCT FROM $1::varchar OR status_reason <> $2::varchar THEN NOW() ELSE status_changed_at END,
		status = $1::varchar, status_reason = $2::varchar, retry_at = $3, updated_at = CURRENT_TIMESTAMP
		WHERE session_id = $4`, status, reason, retryAt, sessionID)
	return err
}

// MarkDisconnected is for outages without a known cause. It keeps the cause of an outage
// that is already recorded, such as a temporary ban.
func MarkDisconnected(sessionID, reason string) error {
	_, err := DB.Exec(`UPDATE api_sessions SET
		status_changed_at = CASE WHEN status IS DISTINCT FROM 'DISCONNECTED' OR status_reason <> $1::varchar THEN NOW() ELSE status_changed_at END,
		status = 'DISCONNECTED', status_reason = $1::varchar, retry_at = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE session_id = $2 AND (status IS DISTINCT FROM 'DISCONNECTED' OR status_reason = '')`, reason, sessionID)
	return err
}

type SessionDetail struct {
	Reason          string
	StatusChangedAt *time.Time // nil until the status changes for the first time
	RetryAt         *time.Time
	WebhookEvents   string
}

func GetSessionDetail(sessionID string) (d SessionDetail, err error) {
	err = DB.QueryRow(`SELECT status_reason, status_changed_at, retry_at, webhook_events FROM api_sessions WHERE session_id = $1`, sessionID).
		Scan(&d.Reason, &d.StatusChangedAt, &d.RetryAt, &d.WebhookEvents)
	return
}

func UpdateSessionJID(sessionID, jid, phoneNumber string) error {
	query := `UPDATE api_sessions SET jid = $1, phone_number = $2, updated_at = CURRENT_TIMESTAMP WHERE session_id = $3`
	_, err := DB.Exec(query, jid, phoneNumber, sessionID)
	return err
}

func DeleteSessionData(sessionID string) error {
	query := `DELETE FROM api_sessions WHERE session_id = $1`
	_, err := DB.Exec(query, sessionID)
	webhookCache.Delete(sessionID)
	return err
}

func GetAllSessions() ([]map[string]interface{}, error) {
	query := `SELECT session_id, webhook_url, status, jid, COALESCE(phone_number, ''), created_at, COALESCE(updated_at, created_at) FROM api_sessions`
	rows, err := DB.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	sessions := make([]map[string]interface{}, 0)
	for rows.Next() {
		var id, status, jid, phoneNumber string
		var webhookURL sql.NullString
		var createdAt, updatedAt time.Time
		if err := rows.Scan(&id, &webhookURL, &status, &jid, &phoneNumber, &createdAt, &updatedAt); err != nil {
			return nil, err
		}

		session := map[string]interface{}{
			"id":           id,
			"status":       status,
			"jid":          jid,
			"phone_number": phoneNumber,
			"created_at":   createdAt.Format(time.RFC3339),
			"updated_at":   updatedAt.Format(time.RFC3339),
		}
		if webhookURL.Valid && webhookURL.String != "" {
			session["webhook_url"] = webhookURL.String
		} else {
			session["webhook_url"] = nil
		}
		sessions = append(sessions, session)
	}
	return sessions, nil
}

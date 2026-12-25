package whatsapp

import (
	"database/sql"
	"errors"
	"log"
	"time"

	"go.mau.fi/whatsmeow"

	"golang-whatsapp-bot/internal/database"
)

var (
	// WhatsApp drops connections routinely and whatsmeow reconnects within seconds,
	// so an outage is only reported once it lasts this long.
	disconnectGrace = 30 * time.Second
	reconnectDelay  = 5 * time.Minute

	emitConnection = func(sessionID string, ev ConnectionEvent) {
		dispatchWebhook(sessionID, "connection.update", ev)
	}
)

// ConnectionEvent is the payload of the connection.update webhook event.
type ConnectionEvent struct {
	Status        string    `json:"status"`           // CONNECTED, DISCONNECTED or LOGGED_OUT
	Reason        string    `json:"reason,omitempty"` // empty when CONNECTED
	WillReconnect bool      `json:"willReconnect"`
	Timestamp     time.Time `json:"timestamp"`
	// When the server will connect again by itself, if that time is fixed.
	RetryAt *time.Time `json:"retryAt,omitempty"`
}

// notifyConnected reports CONNECTED unless that is already what the receiver knows.
func (cs *ClientSession) notifyConnected() {
	cs.report(ConnectionEvent{Status: "CONNECTED"})
}

// notifyDown reports an outage that will not resolve by itself within seconds.
func (cs *ClientSession) notifyDown(status, reason string, willReconnect bool) {
	cs.report(ConnectionEvent{Status: status, Reason: reason, WillReconnect: willReconnect})
}

func (cs *ClientSession) report(ev ConnectionEvent) {
	cs.mu.Lock()
	cs.stopDownTimer()
	if cs.closed || cs.reported.Status == ev.Status && cs.reported.Reason == ev.Reason {
		cs.mu.Unlock()
		return
	}
	cs.reported = ev
	cs.mu.Unlock()
	ev.Timestamp = time.Now()
	emitConnection(cs.SessionID, ev)
}

// connectionLost starts the grace period; reconnecting before it ends reports nothing.
func (cs *ClientSession) connectionLost() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closed || cs.downTimer != nil || cs.reported.Status == "DISCONNECTED" {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(disconnectGrace, func() {
		cs.mu.Lock()
		current := cs.downTimer == timer
		cs.mu.Unlock()
		if current {
			cs.notifyDown("DISCONNECTED", "connection_lost", true)
		}
	})
	cs.downTimer = timer
}

// stopDownTimer must be called with cs.mu held.
func (cs *ClientSession) stopDownTimer() {
	if cs.downTimer != nil {
		cs.downTimer.Stop()
		cs.downTimer = nil
	}
}

// close silences the session so that a replaced client cannot report anything.
func (cs *ClientSession) close() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.closed = true
	cs.stopDownTimer()
}

func (cs *ClientSession) isClosed() bool {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.closed
}

// connectionFailed handles failures after which whatsmeow gives up. A zero retryAfter
// means that someone has to act first.
func (cs *ClientSession) connectionFailed(reason string, retryAfter time.Duration) {
	if cs.isClosed() {
		return
	}
	retryAt := retryTime(retryAfter)
	_ = database.SetSessionStatus(cs.SessionID, "DISCONNECTED", reason, retryAt)
	cs.report(ConnectionEvent{Status: "DISCONNECTED", Reason: reason, WillReconnect: retryAt != nil, RetryAt: retryAt})
	if retryAfter > 0 {
		cs.reconnectLater(retryAfter)
	}
}

func retryTime(after time.Duration) *time.Time {
	if after <= 0 {
		return nil
	}
	at := time.Now().Add(after).Truncate(time.Second)
	return &at
}

// banWait is how long a temporary ban recorded before a server restart still lasts.
func banWait(sessionID string) time.Duration {
	d, err := database.GetSessionDetail(sessionID)
	if err != nil || d.Reason != "temporary_ban" || d.RetryAt == nil {
		return 0
	}
	return max(time.Until(*d.RetryAt), 0)
}

// reconnectLater connects again after failures that whatsmeow does not retry itself.
func (cs *ClientSession) reconnectLater(delay time.Duration) {
	time.AfterFunc(delay, func() {
		if cur, ok := Manager.GetSession(cs.SessionID); !ok || cur != cs || cs.Client.IsConnected() {
			return
		}
		if err := cs.Client.Connect(); err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			log.Printf("Failed to reconnect session %s: %v", cs.SessionID, err)
			_ = database.SetSessionStatus(cs.SessionID, "DISCONNECTED", "connect_failure", retryTime(reconnectDelay))
			cs.reconnectLater(reconnectDelay)
		}
	})
}

// retryRestore keeps trying to start a session that failed to start with the server.
func retryRestore(sessionID string) {
	delay := 30 * time.Second
	for {
		time.Sleep(delay)
		_, _, status, jid, err := database.GetSessionData(sessionID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (jid == "" || status == "LOGGED_OUT") {
			return
		}
		if err == nil {
			started, err := startSession(sessionID, true, banWait(sessionID))
			if err == nil {
				if started != nil {
					log.Printf("Session %s restored after retry", sessionID)
				}
				return
			}
			log.Printf("Failed to restore session %s: %v", sessionID, err)
		}
		delay = min(delay*2, reconnectDelay)
	}
}

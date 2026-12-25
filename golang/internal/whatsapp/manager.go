package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"golang-whatsapp-bot/internal/database"
)

type CachedMediaMessage struct {
	Message   *waProto.Message
	Mimetype  string
	ExpiresAt time.Time
}

var (
	Manager = &SessionManager{
		sessions:   make(map[string]*ClientSession),
		mediaCache: make(map[string]CachedMediaMessage),
	}
)

func init() {
	// Periodic cleanup of expired cached media messages every 30 minutes
	go func() {
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			Manager.PruneExpiredMedia()
		}
	}()
}

// SetDeviceName sets the name shown in WhatsApp's "Linked devices" list.
// It only applies to devices paired after the change.
func SetDeviceName(name string) {
	if name != "" {
		store.DeviceProps.Os = proto.String(name)
	}
}

// StartLogPruner deletes webhook/message logs older than 7 days every 6 hours.
func StartLogPruner() {
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			database.PruneOldLogs()
			<-ticker.C
		}
	}()
}

type ClientSession struct {
	mu        sync.RWMutex
	SessionID string
	Client    *whatsmeow.Client
	QRChan    <-chan whatsmeow.QRChannelItem
	latestQR  string
	cancel    context.CancelFunc

	// Connection reporting, see connection.go.
	reported  ConnectionEvent
	downTimer *time.Timer
	closed    bool
}

func (cs *ClientSession) SetLatestQR(qr string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.latestQR = qr
}

func (cs *ClientSession) GetLatestQR() string {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return cs.latestQR
}

type SessionManager struct {
	sync.RWMutex
	sessions   map[string]*ClientSession
	mediaMu    sync.RWMutex
	mediaCache map[string]CachedMediaMessage
}

func (sm *SessionManager) CacheMedia(sessionID, messageID string, msg *waProto.Message, mimetype string) {
	sm.mediaMu.Lock()
	defer sm.mediaMu.Unlock()
	key := sessionID + ":" + messageID
	sm.mediaCache[key] = CachedMediaMessage{
		Message:   msg,
		Mimetype:  mimetype,
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}
}

func (sm *SessionManager) GetCachedMedia(sessionID, messageID string) (CachedMediaMessage, bool) {
	sm.mediaMu.RLock()
	defer sm.mediaMu.RUnlock()
	key := sessionID + ":" + messageID
	item, ok := sm.mediaCache[key]
	if !ok || time.Now().After(item.ExpiresAt) {
		return CachedMediaMessage{}, false
	}
	return item, true
}

func (sm *SessionManager) PruneExpiredMedia() {
	sm.mediaMu.Lock()
	defer sm.mediaMu.Unlock()
	now := time.Now()
	for k, v := range sm.mediaCache {
		if now.After(v.ExpiresAt) {
			delete(sm.mediaCache, k)
		}
	}
}

func (sm *SessionManager) AddSession(sessionID string, client *whatsmeow.Client, qrChan <-chan whatsmeow.QRChannelItem, cancel context.CancelFunc) *ClientSession {
	sm.Lock()
	defer sm.Unlock()
	cs := &ClientSession{
		SessionID: sessionID,
		Client:    client,
		QRChan:    qrChan,
		cancel:    cancel,
	}
	sm.sessions[sessionID] = cs
	return cs
}

func (sm *SessionManager) GetSession(sessionID string) (*ClientSession, bool) {
	sm.RLock()
	defer sm.RUnlock()
	session, exists := sm.sessions[sessionID]
	return session, exists
}

func (sm *SessionManager) RuntimeState(sessionID string) string {
	sm.RLock()
	session, exists := sm.sessions[sessionID]
	sm.RUnlock()
	if !exists || session == nil || session.Client == nil {
		return "stopped"
	}
	if session.Client.IsConnected() {
		return "socket"
	}
	return "pending"
}

func (sm *SessionManager) RemoveSession(sessionID string) {
	sm.Lock()
	session, exists := sm.sessions[sessionID]
	if exists {
		delete(sm.sessions, sessionID)
	}
	sm.Unlock()

	if exists && session != nil {
		session.close()
		if session.cancel != nil {
			session.cancel()
		}
		if session.Client != nil {
			session.Client.Disconnect()
		}
	}
}

func (sm *SessionManager) DisconnectAll() {
	sm.Lock()
	defer sm.Unlock()
	for _, s := range sm.sessions {
		s.close()
		if s.cancel != nil {
			s.cancel()
		}
		if s.Client != nil {
			s.Client.Disconnect()
		}
	}
}

// startLocks holds one mutex per session ID so that a restart request and a background
// retry cannot create two clients for the same device.
var startLocks sync.Map

// InitSession starts a session, replacing the running client if there is one.
func InitSession(sessionID string) (*ClientSession, error) {
	return startSession(sessionID, false, 0)
}

// startSession returns nil without an error when onlyIfStopped is set and the session runs.
// A paired session is loaded at once but connects only after wait.
func startSession(sessionID string, onlyIfStopped bool, wait time.Duration) (*ClientSession, error) {
	lock, _ := startLocks.LoadOrStore(sessionID, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	if onlyIfStopped {
		if _, running := Manager.GetSession(sessionID); running {
			return nil, nil
		}
	}

	// Clean up any previous active client for this sessionID first
	Manager.RemoveSession(sessionID)

	_, _, _, jidStr, err := database.GetSessionData(sessionID)

	var deviceStore *store.Device
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("failed to read session: %w", err)
	}
	if err == nil && jidStr != "" {
		if jid, parseErr := types.ParseJID(jidStr); parseErr == nil {
			// Do not fall through on an error: a paired session would ask for a new QR.
			deviceStore, err = database.WhatsmeowStore.GetDevice(context.Background(), jid)
			if err != nil {
				return nil, fmt.Errorf("failed to load device: %w", err)
			}
		}
	}
	if deviceStore == nil {
		deviceStore = database.WhatsmeowStore.NewDevice()
	}

	clientLog := waLog.Stdout("Client", "WARN", true)
	client := whatsmeow.NewClient(deviceStore, clientLog)
	// Keep trying if the network is down at startup. whatsmeow does not retry unpaired
	// devices but would still hide the error, so those must fail visibly instead.
	client.InitialAutoReconnect = client.Store.ID != nil

	ctx, cancel := context.WithCancel(context.Background())

	var qrChan <-chan whatsmeow.QRChannelItem
	if client.Store.ID == nil {
		qr, err := client.GetQRChannel(ctx)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("failed to get QR channel: %v", err)
		}
		qrChan = qr
	}

	// Registered before connecting because events can arrive during Connect. The status
	// becomes CONNECTED only when WhatsApp confirms it.
	cs := Manager.AddSession(sessionID, client, qrChan, cancel)
	if client.Store.ID != nil {
		_ = database.MarkDisconnected(sessionID, "")
	} else {
		_ = database.UpdateSessionStatus(sessionID, "STARTING")
	}
	client.AddEventHandler(func(evt interface{}) {
		handleEvent(cs, evt)
	})

	if wait > 0 && client.Store.ID != nil {
		cs.reconnectLater(wait)
		return cs, nil
	}

	err = client.Connect()
	if err != nil {
		Manager.RemoveSession(sessionID)
		return nil, fmt.Errorf("failed to connect client: %w", err)
	}

	// Start QR listener routine if needed
	if qrChan != nil {
		go func() {
			for evt := range qrChan {
				switch evt.Event {
				case "code":
					_ = database.UpdateSessionStatus(sessionID, "QR_PENDING")
					cs.SetLatestQR(evt.Code)
				case "success":
					cs.SetLatestQR("")
					if client.Store.ID != nil {
						_ = database.UpdateSessionJID(sessionID, client.Store.ID.String(), client.Store.ID.User)
					}
					_ = database.UpdateSessionStatus(sessionID, "CONNECTED")
				case "timeout", "err-client-outdated":
					cs.SetLatestQR("")
					reason := "qr_expired"
					if evt.Event != "timeout" {
						reason = "client_outdated"
					}
					_ = database.SetSessionStatus(sessionID, "DISCONNECTED", reason, nil)
				}
			}
		}()
	}

	return cs, nil
}

func RestoreSessions() {
	sessions, err := database.GetAllSessions()
	if err != nil {
		log.Printf("Failed to restore sessions: %v", err)
		return
	}

	for _, s := range sessions {
		id, _ := s["id"].(string)
		status, _ := s["status"].(string)
		jidStr, _ := s["jid"].(string)

		if id == "" || status == "LOGGED_OUT" {
			continue
		}

		// Only restore sessions that were paired (have a stored JID)
		if jidStr == "" {
			_ = database.UpdateSessionStatus(id, "DISCONNECTED")
			continue
		}

		wait := banWait(id)
		if wait > 0 {
			log.Printf("Session %s is temporarily banned, connecting in %s", id, wait.Round(time.Second))
		}
		_, err = startSession(id, false, wait)
		if err != nil {
			log.Printf("Failed to restore session %s, retrying in background: %v", id, err)
			if wait == 0 {
				_ = database.SetSessionStatus(id, "DISCONNECTED", "connect_failure", nil)
			}
			emitConnection(id, ConnectionEvent{Status: "DISCONNECTED", Reason: "connect_failure", WillReconnect: true, Timestamp: time.Now()})
			go retryRestore(id)
		} else {
			log.Printf("Session %s restored", id)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func handleEvent(cs *ClientSession, evt interface{}) {
	sessionID, client := cs.SessionID, cs.Client

	switch v := evt.(type) {
	case *events.PairSuccess:
		cs.SetLatestQR("")
		_ = database.UpdateSessionJID(sessionID, v.ID.String(), v.ID.User)
		_ = database.UpdateSessionStatus(sessionID, "CONNECTED")

	case *events.Connected:
		if cs.isClosed() {
			return
		}
		cs.SetLatestQR("")
		if client.Store.ID != nil {
			_ = database.UpdateSessionJID(sessionID, client.Store.ID.String(), client.Store.ID.User)
		}
		_ = database.UpdateSessionStatus(sessionID, "CONNECTED")
		cs.notifyConnected()

	case *events.LoggedOut:
		if cs.isClosed() {
			return
		}
		_ = database.SetSessionStatus(sessionID, "LOGGED_OUT", "logged_out", nil)
		cs.notifyDown("LOGGED_OUT", "logged_out", false)
		Manager.RemoveSession(sessionID)

	case *events.Disconnected:
		// Also sent for unpaired clients waiting for a QR scan, which are not worth reporting.
		if cs.isClosed() {
			return
		}
		if client.Store.ID != nil {
			_ = database.MarkDisconnected(sessionID, "connection_lost")
			cs.connectionLost()
		} else {
			_ = database.MarkDisconnected(sessionID, "")
		}

	// whatsmeow does not reconnect by itself after any of the following.
	case *events.TemporaryBan:
		// Trying again before the ban ends could prolong it.
		cs.connectionFailed("temporary_ban", max(v.Expire+time.Minute, reconnectDelay))
		log.Printf("Session %s is temporarily banned: %s", sessionID, v)

	case *events.ConnectFailure:
		cs.connectionFailed("connect_failure", reconnectDelay)
		log.Printf("Session %s was refused by WhatsApp: %s", sessionID, v.Reason)

	case *events.StreamReplaced:
		// Another server uses the same device; reconnecting would make both fight over it.
		cs.connectionFailed("stream_replaced", 0)
		log.Printf("Session %s was taken over by another connection", sessionID)

	case *events.ClientOutdated:
		cs.connectionFailed("client_outdated", 0)
		log.Printf("Session %s was refused: whatsmeow is outdated and must be updated", sessionID)

	case *events.Message:
		if v.Message != nil {
			var mimetype string
			switch {
			case v.Message.ImageMessage != nil:
				mimetype = v.Message.ImageMessage.GetMimetype()
			case v.Message.VideoMessage != nil:
				mimetype = v.Message.VideoMessage.GetMimetype()
			case v.Message.AudioMessage != nil:
				mimetype = v.Message.AudioMessage.GetMimetype()
			case v.Message.DocumentMessage != nil:
				mimetype = v.Message.DocumentMessage.GetMimetype()
			case v.Message.StickerMessage != nil:
				mimetype = v.Message.StickerMessage.GetMimetype()
			}
			if mimetype != "" && v.Info.ID != "" {
				Manager.CacheMedia(sessionID, v.Info.ID, v.Message, mimetype)
			}
		}
		dispatchWebhook(sessionID, "messages.upsert", v)

	case *events.Receipt:
		switch v.Type {
		case types.ReceiptTypeDelivered:
			for _, id := range v.MessageIDs {
				database.UpdateMessageStatus(sessionID, id, "DELIVERED")
			}
		case types.ReceiptTypeRead, types.ReceiptTypeReadSelf:
			for _, id := range v.MessageIDs {
				database.UpdateMessageStatus(sessionID, id, "READ")
			}
		}
		dispatchWebhook(sessionID, "message-receipt.update", v)

	case *events.ChatPresence:
		dispatchWebhook(sessionID, "presence.update", v)

	case *events.CallOffer:
		dispatchWebhook(sessionID, "call.offer", v)
	}
}

package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"golang-whatsapp-bot/internal/database"
	"golang-whatsapp-bot/internal/whatsapp"
)

const (
	maxBatchMessages = 1000
	// At the default pace this takes about 14 hours, well before queued messages expire.
	maxPendingMessages = 5000
)

var sendDelayMin, sendDelayMax time.Duration // set by NewSendWorker

// QueueItem is either a text message (text) or a media message (type and url). Base64 is
// not supported because the files would have to be stored in the database.
type QueueItem struct {
	To       string `json:"to"`
	Text     string `json:"text,omitempty"`
	Type     string `json:"type,omitempty"`
	URL      string `json:"url,omitempty"`
	Caption  string `json:"caption,omitempty"`
	FileName string `json:"fileName,omitempty"`
	Mimetype string `json:"mimetype,omitempty"`
	Ptt      bool   `json:"ptt,omitempty"`
}

type QueueReq struct {
	Messages []QueueItem `json:"messages"`
}

func (it QueueItem) validate() error {
	if _, ok := parseJID(it.To); !ok {
		return errors.New("invalid or missing to")
	}
	if it.Type == "" {
		if it.Text == "" {
			return errors.New("needs text, or type and url")
		}
		if it.URL != "" {
			return errors.New("url needs type")
		}
		return nil
	}
	if _, ok := mediaTypes[it.Type]; !ok {
		return errors.New("type must be image, video, audio, document or sticker")
	}
	if it.Text != "" {
		return errors.New("use caption instead of text for media")
	}
	if !validWebhookURL(it.URL) {
		return errors.New("media needs a valid http or https url")
	}
	return nil
}

// NewSendWorker builds the worker that sends what QueueMessages stores, with a random
// pause of minSeconds to maxSeconds between messages.
func NewSendWorker(minSeconds, maxSeconds int) *whatsapp.SendWorker {
	sendDelayMin = time.Duration(minSeconds) * time.Second
	sendDelayMax = time.Duration(max(minSeconds, maxSeconds)) * time.Second
	return &whatsapp.SendWorker{
		Store: database.SendQueue{},
		Ready: func(sessionID string) bool {
			session, ok := whatsapp.Manager.GetSession(sessionID)
			return ok && session.Client.IsConnected() && session.Client.IsLoggedIn()
		},
		Send:     sendQueued,
		MinDelay: sendDelayMin,
		MaxDelay: sendDelayMax,
		Poll:     time.Second,
	}
}

func sendQueued(m database.QueuedMessage) error {
	session, ok := whatsapp.Manager.GetSession(m.SessionID)
	if !ok {
		return whatsapp.ErrNotSent
	}
	var item QueueItem
	if err := json.Unmarshal(m.Payload, &item); err != nil {
		return err
	}
	jid, ok := parseJID(item.To)
	if !ok {
		return errors.New("invalid recipient")
	}

	var msg *waProto.Message
	if item.Type != "" {
		var apiErr *mediaError
		msg, apiErr = buildMediaMessage(session.Client, &MediaMsgReq{
			Type: item.Type, URL: item.URL, Caption: item.Caption,
			FileName: item.FileName, Mimetype: item.Mimetype, Ptt: item.Ptt,
		}, nil)
		if apiErr != nil {
			if !session.Client.IsLoggedIn() {
				return whatsapp.ErrNotSent
			}
			return errors.New(apiErr.message)
		}
	} else {
		msg = &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String(item.Text)}}
		simulateTyping(session.Client, jid)
	}

	_, err := sendAndLog(session, m.SessionID, jid, msg, whatsmeow.SendRequestExtra{ID: m.MessageID})
	if errors.Is(err, whatsmeow.ErrNotConnected) || errors.Is(err, whatsmeow.ErrNotLoggedIn) {
		return whatsapp.ErrNotSent
	}
	return err
}

// QueueMessages stores messages to be sent one by one with a pause in between.
func QueueMessages(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	session, ok := whatsapp.Manager.GetSession(sessionID)
	// A short disconnection is fine: the queue waits for the session to come back.
	if !ok || session.Client.Store.ID == nil {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}

	var req QueueReq
	if err := c.BodyParser(&req); err != nil || len(req.Messages) == 0 {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}
	if len(req.Messages) > maxBatchMessages {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": fmt.Sprintf("At most %d messages per request", maxBatchMessages)}})
	}

	messages := make([]database.QueuedMessage, len(req.Messages))
	result := make([]fiber.Map, len(req.Messages))
	for i, item := range req.Messages {
		if err := item.validate(); err != nil {
			return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": fmt.Sprintf("Message at index %d: %v", i, err)}})
		}
		jid, _ := parseJID(item.To)
		payload, err := json.Marshal(item)
		if err != nil {
			return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
		}
		id := session.Client.GenerateMessageID()
		messages[i] = database.QueuedMessage{MessageID: id, Recipient: jid.String(), Payload: payload}
		result[i] = fiber.Map{"to": jid.String(), "messageId": id}
	}

	waiting, err := database.CountPendingMessages(sessionID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to queue messages"}})
	}
	if waiting+len(messages) > maxPendingMessages {
		return c.Status(429).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "QUEUE_FULL", "message": fmt.Sprintf("Queue is full, %d of %d messages are still waiting", waiting, maxPendingMessages)}})
	}

	batchID := GenerateAPIKey()[:16]
	if err := database.EnqueueMessages(sessionID, batchID, messages); err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to queue messages"}})
	}
	pause := (sendDelayMin + sendDelayMax) / 2
	return c.Status(202).JSON(fiber.Map{
		"success": true,
		"data": fiber.Map{
			"batchId":          batchID,
			"total":            len(messages),
			"estimatedSeconds": int((time.Duration(waiting+len(messages)) * pause).Seconds()),
			"messages":         result,
		},
	})
}

func ListQueue(c *fiber.Ctx) error {
	batches, err := database.ListSendBatches(c.Params("sessionId"), "")
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to read queue"}})
	}
	return c.JSON(fiber.Map{"success": true, "data": batches})
}

func GetQueueBatch(c *fiber.Ctx) error {
	sessionID, batchID := c.Params("sessionId"), c.Params("batchId")
	batches, err := database.ListSendBatches(sessionID, batchID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to read queue"}})
	}
	if len(batches) == 0 {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_FOUND", "message": "Batch not found"}})
	}
	messages, err := database.ListBatchMessages(sessionID, batchID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to read queue"}})
	}
	return c.JSON(fiber.Map{"success": true, "data": struct {
		database.SendBatch
		Messages []database.SendBatchMessage `json:"messages"`
	}{batches[0], messages}})
}

func CancelQueueBatch(c *fiber.Ctx) error {
	sessionID, batchID := c.Params("sessionId"), c.Params("batchId")
	batches, err := database.ListSendBatches(sessionID, batchID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to cancel batch"}})
	}
	if len(batches) == 0 {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_FOUND", "message": "Batch not found"}})
	}
	cancelled, err := database.CancelBatch(sessionID, batchID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to cancel batch"}})
	}
	return c.JSON(fiber.Map{"success": true, "data": fiber.Map{"batchId": batchID, "cancelled": cancelled}})
}

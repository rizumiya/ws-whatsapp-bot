package handlers

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	qrcode "github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"golang-whatsapp-bot/internal/api/middlewares"
	"golang-whatsapp-bot/internal/database"
	"golang-whatsapp-bot/internal/whatsapp"
)

func GenerateAPIKey() string {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return ""
	}
	return hex.EncodeToString(bytes)
}

// initSession is replaced in tests, which must not connect to WhatsApp.
var initSession = whatsapp.InitSession

func GetSessions(c *fiber.Ctx) error {
	sessions, err := database.GetAllSessions()
	if err != nil {
		return c.Status(500).JSON(fiber.Map{
			"success": false,
			"error":   fiber.Map{"message": "Failed to retrieve sessions"},
		})
	}
	if prefix := middlewares.SessionPrefix(c); prefix != "" {
		sessions = slices.DeleteFunc(sessions, func(s map[string]interface{}) bool {
			id, _ := s["id"].(string)
			return !strings.HasPrefix(id, prefix)
		})
	}
	for i := range sessions {
		if id, ok := sessions[i]["id"].(string); ok {
			sessions[i]["runtime"] = whatsapp.Manager.RuntimeState(id)
			if session, exists := whatsapp.Manager.GetSession(id); exists && session.Client.Store.ID != nil {
				sessions[i]["phone_number"] = session.Client.Store.ID.User
			}
		}
	}
	return c.JSON(fiber.Map{
		"success": true,
		"data":    sessions,
	})
}

type CreateSessionReq struct {
	SessionID  string `json:"sessionId"`
	WebhookURL string `json:"webhookUrl"`

	Events json.RawMessage `json:"events"` // see parseEvents
}

// parseEvents reads the optional list of webhook events. A missing field or null means all
// events, which is stored as "".
func parseEvents(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var events []string
	if err := json.Unmarshal(raw, &events); err != nil || len(events) == 0 {
		return "", errors.New("events must be a non-empty list, or null for all events")
	}
	for _, e := range events {
		if !slices.Contains(whatsapp.WebhookEvents, e) {
			return "", fmt.Errorf("unknown event %q, use %s", e, strings.Join(whatsapp.WebhookEvents, ", "))
		}
	}
	slices.Sort(events)
	return strings.Join(slices.Compact(events), ","), nil
}

// eventList is the response form of stored events; nil means all.
func eventList(events string) []string {
	if events == "" {
		return nil
	}
	return strings.Split(events, ",")
}

func CreateSession(c *fiber.Ctx) error {
	var req CreateSessionReq
	if err := c.BodyParser(&req); err != nil || req.SessionID == "" {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}

	match, _ := regexp.MatchString("^[a-zA-Z0-9_-]+$", req.SessionID)
	if !match || len(req.SessionID) < 3 || len(req.SessionID) > 64 {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": "Invalid sessionId format"}})
	}

	req.WebhookURL = strings.TrimSpace(req.WebhookURL)
	if req.WebhookURL != "" && !validWebhookURL(req.WebhookURL) {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": "webhookUrl must be a valid http or https URL"}})
	}

	events, err := parseEvents(req.Events)
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": err.Error()}})
	}

	// Refused before looking the session up, so that this does not reveal whether it exists.
	if prefix := middlewares.SessionPrefix(c); !strings.HasPrefix(req.SessionID, prefix) {
		return c.Status(403).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "FORBIDDEN", "message": "This key can only manage sessions that start with " + prefix}})
	}

	// Check if exists
	_, _, _, _, err = database.GetSessionData(req.SessionID)
	if err == nil {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "ALREADY_EXISTS", "message": "Session already exists"}})
	}
	if !errors.Is(err, sql.ErrNoRows) {
		// Saving now could overwrite the key of a session that exists after all.
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to save session"}})
	}

	plainAPIKey := GenerateAPIKey()
	hashedAPIKey := middlewares.HashAPIKey(plainAPIKey)
	if err := database.SaveSessionData(req.SessionID, hashedAPIKey, req.WebhookURL, "STARTING"); err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to save session"}})
	}

	err = database.SetWebhookEvents(req.SessionID, events)
	if err == nil {
		_, err = initSession(req.SessionID)
	}
	if err != nil {
		// The key was never shown, so remove the session to let the caller try again.
		log.Printf("Failed to create session %s: %v", req.SessionID, err)
		if err := database.DeleteSessionData(req.SessionID); err != nil {
			log.Printf("Failed to clean up session %s: %v", req.SessionID, err)
		}
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to initialize session"}})
	}

	return c.JSON(fiber.Map{
		"success": true,
		"data": fiber.Map{
			"sessionId": req.SessionID,
			"apiKey":    plainAPIKey,
			"status":    "STARTING",
		},
	})
}

// RegenerateAPIKey issues a new session API key (master key only). The old key stops
// working immediately; the WhatsApp connection is untouched.
func RegenerateAPIKey(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	plain := GenerateAPIKey()
	if plain == "" {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to generate API key"}})
	}
	ok, err := database.UpdateSessionAPIKey(sessionID, middlewares.HashAPIKey(plain))
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to update API key"}})
	}
	if !ok {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_FOUND", "message": "Session not found"}})
	}
	return c.JSON(fiber.Map{
		"success": true,
		"data":    fiber.Map{"sessionId": sessionID, "apiKey": plain},
	})
}

func validWebhookURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

type UpdateWebhookReq struct {
	// Raw so that a missing field (error) differs from null (clear the webhook).
	WebhookURL json.RawMessage `json:"webhookUrl"`
	Events     json.RawMessage `json:"events"` // missing: unchanged, null: all events
}

// UpdateWebhook changes the webhook URL of a session (master key only, because the
// server itself sends requests to that URL). null or "" turns the webhook off.
func UpdateWebhook(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")

	var req UpdateWebhookReq
	if err := c.BodyParser(&req); err != nil || len(req.WebhookURL) == 0 {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}

	var webhookURL string // stays empty for null
	if err := json.Unmarshal(req.WebhookURL, &webhookURL); err != nil {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}
	webhookURL = strings.TrimSpace(webhookURL)
	if webhookURL != "" && !validWebhookURL(webhookURL) {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": "webhookUrl must be a valid http or https URL"}})
	}

	events, err := parseEvents(req.Events)
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": err.Error()}})
	}
	if len(req.Events) > 0 {
		if err := database.SetWebhookEvents(sessionID, events); err != nil {
			return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to update webhook"}})
		}
	}

	ok, err := database.UpdateSessionWebhook(sessionID, webhookURL)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to update webhook"}})
	}
	if !ok {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_FOUND", "message": "Session not found"}})
	}

	var result interface{}
	if webhookURL != "" {
		result = webhookURL
	}
	return c.JSON(fiber.Map{
		"success": true,
		"data":    fiber.Map{"sessionId": sessionID, "webhookUrl": result},
	})
}

func GetSessionStatus(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	_, webhookUrl, status, jidStr, err := database.GetSessionData(sessionID)
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_FOUND", "message": "Session not found"}})
	}

	detail, err := database.GetSessionDetail(sessionID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to read session"}})
	}

	phoneNumber := ""
	if session, ok := whatsapp.Manager.GetSession(sessionID); ok && session.Client.Store.ID != nil {
		phoneNumber = session.Client.Store.ID.User
	} else if jidStr != "" {
		if parsed, parseErr := types.ParseJID(jidStr); parseErr == nil {
			phoneNumber = parsed.User
		}
	}

	return c.JSON(fiber.Map{
		"success": true,
		"data": fiber.Map{
			"id":           sessionID,
			"phone_number": phoneNumber,
			"status":       status,
			"webhook_url":  webhookUrl,
			"runtime":      whatsapp.Manager.RuntimeState(sessionID),

			"reason":          nullable(detail.Reason),
			"statusChangedAt": utc(detail.StatusChangedAt),
			"retryAt":         utc(detail.RetryAt),
			"events":          eventList(detail.WebhookEvents),
		},
	})
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func GetQR(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	session, ok := whatsapp.Manager.GetSession(sessionID)
	if !ok {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_FOUND", "message": "Session not active"}})
	}

	qr := session.GetLatestQR()
	if qr != "" {
		// qrImage: PNG data URL so clients (and the dashboard) need no QR library.
		png, err := qrcode.Encode(qr, qrcode.Medium, 320)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to render QR image"}})
		}
		return c.JSON(fiber.Map{
			"success": true,
			"data": fiber.Map{
				"qr":      qr,
				"qrImage": "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
			},
		})
	}

	if session.Client.IsConnected() && session.Client.IsLoggedIn() {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session already connected"}})
	}

	return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_FOUND", "message": "QR not available, wait or restart"}})
}

type PairingCodeReq struct {
	PhoneNumber string `json:"phoneNumber"`
}

func GetPairingCode(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	session, ok := whatsapp.Manager.GetSession(sessionID)
	if !ok {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_ACTIVE", "message": "Session not active"}})
	}

	var req PairingCodeReq
	if err := c.BodyParser(&req); err != nil || req.PhoneNumber == "" {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}

	code, err := session.Client.PairPhone(context.Background(), req.PhoneNumber, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "PAIRING_ERROR", "message": fmt.Sprintf("Failed to get pairing code: %v", err)}})
	}

	return c.JSON(fiber.Map{
		"success": true,
		"data": fiber.Map{
			"code": code,
		},
	})
}

func RestartSession(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	_, err := initSession(sessionID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to restart session"}})
	}

	return c.JSON(fiber.Map{
		"success": true,
		"message": "Session restart initiated",
	})
}

func LogoutSession(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")

	session, ok := whatsapp.Manager.GetSession(sessionID)
	if ok {
		if session.Client.IsConnected() && session.Client.IsLoggedIn() {
			if err := session.Client.Logout(context.Background()); err != nil && session.Client.Store != nil {
				_ = session.Client.Store.Delete(context.Background())
			}
		} else if session.Client.Store != nil && session.Client.Store.ID != nil {
			_ = session.Client.Store.Delete(context.Background())
		}
		whatsapp.Manager.RemoveSession(sessionID)
	} else {
		// Clean up stored device from WhatsmeowStore if session wasn't in memory
		_, _, _, jidStr, err := database.GetSessionData(sessionID)
		if err == nil && jidStr != "" {
			if jid, parseErr := types.ParseJID(jidStr); parseErr == nil {
				if dev, devErr := database.WhatsmeowStore.GetDevice(context.Background(), jid); devErr == nil && dev != nil {
					_ = dev.Delete(context.Background())
				}
			}
		}
	}

	_ = database.DeleteSessionData(sessionID)

	return c.JSON(fiber.Map{
		"success": true,
		"message": "Session logged out and deleted",
	})
}

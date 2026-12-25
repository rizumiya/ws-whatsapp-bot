package middlewares

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"golang-whatsapp-bot/config"
	"golang-whatsapp-bot/internal/database"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v2"
)

var cfg = sync.OnceValue(config.LoadConfig)

const prefixKey = "sessionPrefix"

// provisionerPrefix returns the session prefix that apiKey may manage, or "" if it is not
// a provisioner key.
func provisionerPrefix(apiKey string) string {
	if apiKey == "" {
		return ""
	}
	hashed, prefix := HashAPIKey(apiKey), ""
	for _, p := range cfg().Provisioners {
		if safeCompare(hashed, p.KeyHash) {
			prefix = p.Prefix
		}
	}
	return prefix
}

// SessionPrefix is the prefix the caller is limited to; "" means all sessions.
func SessionPrefix(c *fiber.Ctx) string {
	prefix, _ := c.Locals(prefixKey).(string)
	return prefix
}

func HashAPIKey(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

func safeCompare(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func extractAPIKey(c *fiber.Ctx) string {
	apiKey := c.Get("x-api-key")
	if apiKey == "" {
		auth := c.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			apiKey = strings.TrimPrefix(auth, "Bearer ")
		} else {
			apiKey = auth
		}
	}
	return strings.TrimSpace(apiKey)
}

// ProvisionerAuth accepts the master key and provisioner keys. Handlers without a session in
// the path must respect SessionPrefix; for the others SessionAuth has checked it already.
func ProvisionerAuth() fiber.Handler {
	return func(c *fiber.Ctx) error {
		apiKey := extractAPIKey(c)

		prefix := provisionerPrefix(apiKey)
		c.Locals(prefixKey, prefix)

		if prefix == "" && !safeCompare(apiKey, cfg().MasterAPIKey) {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
				"success": false,
				"error": fiber.Map{
					"code":    "UNAUTHORIZED",
					"message": "Invalid Master API Key",
				},
			})
		}

		return c.Next()
	}
}

func SessionAuth() fiber.Handler {
	return func(c *fiber.Ctx) error {
		apiKey := extractAPIKey(c)

		sessionID := c.Params("sessionId")
		if sessionID == "" {
			pathParts := strings.Split(c.Path(), "/")
			for i, p := range pathParts {
				if p == "sessions" && i+1 < len(pathParts) {
					sessionID = pathParts[i+1]
					break
				}
			}
		}

		prefix := provisionerPrefix(apiKey)
		outside := prefix != "" && !strings.HasPrefix(sessionID, prefix)

		// Sessions outside the prefix must look exactly like missing ones.
		storedKey, _, _, _, err := database.GetSessionData(sessionID)
		if err != nil || outside {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
				"success": false,
				"error": fiber.Map{
					"code":    "NOT_FOUND",
					"message": "Session not found",
				},
			})
		}

		// Master key can access any existing session
		if prefix != "" || safeCompare(apiKey, cfg().MasterAPIKey) {
			return c.Next()
		}

		// Only the hash is compared: the stored value itself must not work as a key, or a
		// leaked database backup would give access to every session.
		if !safeCompare(HashAPIKey(apiKey), storedKey) {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
				"success": false,
				"error": fiber.Map{
					"code":    "UNAUTHORIZED",
					"message": "Invalid Session API Key",
				},
			})
		}

		return c.Next()
	}
}

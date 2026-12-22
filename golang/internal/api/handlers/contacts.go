package handlers

import (
	"context"
	"fmt"
	"slices"

	"github.com/gofiber/fiber/v2"

	"golang-whatsapp-bot/internal/whatsapp"
)

// Checking many numbers quickly looks like scraping and can get the account banned.
const maxPhonesPerCheck = 50

type CheckContactsReq struct {
	Phones []string `json:"phones"`
}

// CheckContacts reports which phone numbers are registered on WhatsApp.
func CheckContacts(c *fiber.Ctx) error {
	session, ok := whatsapp.Manager.GetSession(c.Params("sessionId"))
	if !ok || !session.Client.IsLoggedIn() {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}

	var req CheckContactsReq
	if err := c.BodyParser(&req); err != nil || len(req.Phones) == 0 {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}
	if len(req.Phones) > maxPhonesPerCheck {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": fmt.Sprintf("At most %d phones per request", maxPhonesPerCheck)}})
	}

	phones := make([]string, len(req.Phones))
	var query []string
	for i, raw := range req.Phones {
		phone, ok := whatsapp.NormalizePhone(raw)
		if !ok {
			return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": fmt.Sprintf("Invalid phone number at index %d, use the country code, e.g. 6281234567890", i)}})
		}
		phones[i] = phone
		if !slices.Contains(query, "+"+phone) {
			query = append(query, "+"+phone)
		}
	}

	answers, err := session.Client.IsOnWhatsApp(context.Background(), query)
	if err != nil && answers == nil { // with answers, only caching them locally failed
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": fmt.Sprintf("Failed to check phones: %v", err)}})
	}
	return c.JSON(fiber.Map{"success": true, "data": whatsapp.MatchPhones(phones, answers)})
}

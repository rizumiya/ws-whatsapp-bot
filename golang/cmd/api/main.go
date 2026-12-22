package main

import (
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"golang-whatsapp-bot/config"
	"golang-whatsapp-bot/internal/api/handlers"
	"golang-whatsapp-bot/internal/api/routes"
	"golang-whatsapp-bot/internal/database"
	"golang-whatsapp-bot/internal/whatsapp"
)

func main() {
	cfg := config.LoadConfig()
	database.InitDB(cfg)

	whatsapp.SetDeviceName(cfg.DeviceName)
	whatsapp.StartLogPruner()
	whatsapp.StartWebhookWorker()

	// Restore sessions from DB
	whatsapp.RestoreSessions()

	sendWorker := handlers.NewSendWorker(cfg.SendDelayMin, cfg.SendDelayMax)
	sendWorker.Start()

	app := fiber.New(fiber.Config{
		BodyLimit: config.ParseSize(cfg.MediaBodyLimit, 25*1024*1024),
		// Clients often send group JIDs as 123%40g.us.
		UnescapePath: true,
	})

	app.Use(recover.New())
	app.Use(cors.New())

	app.Get("/health", func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{"success": true, "message": "Server is healthy"})
	})

	if _, err := os.Stat("../public"); err == nil {
		app.Static("/", "../public")
	} else if _, err := os.Stat("./public"); err == nil {
		app.Static("/", "./public")
	}

	routes.SetupRoutes(app)

	// Graceful shutdown handling
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-quit
		log.Println("Shutting down server gracefully...")
		_ = app.ShutdownWithTimeout(3 * time.Second)
	}()

	log.Printf("Server listening on port %s", cfg.Port)
	if err := app.Listen(":" + cfg.Port); err != nil {
		log.Fatalf("Error starting server: %v", err)
	}

	// Listen returns as soon as a shutdown starts, so wait for running requests first.
	<-drained
	sendWorker.Stop(3 * time.Second)
	// The database closes last because
	// events may still be queued until every client is disconnected.
	whatsapp.Manager.DisconnectAll()
	whatsapp.StopWebhookWorker(4 * time.Second)
	_ = database.DB.Close()
}

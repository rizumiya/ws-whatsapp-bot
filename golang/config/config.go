package config

import (
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

type Config struct {
	Port           string
	MasterAPIKey   string
	DBHost         string
	DBPort         string
	DBUser         string
	DBPassword     string
	DBName         string
	MediaBodyLimit string
	DeviceName     string
	SendDelayMin   int // seconds between queued messages
	SendDelayMax   int
}

func LoadConfig() *Config {
	if err := godotenv.Load(".env"); err != nil {
		if errParent := godotenv.Load("../.env"); errParent != nil {
			log.Println("No .env file found, relying on environment variables")
		}
	}

	masterKey := strings.TrimSpace(getEnv("MASTER_API_KEY", ""))
	if masterKey == "" {
		log.Fatal("❌ MASTER_API_KEY environment variable is required and cannot be empty")
	}

	return &Config{
		Port:           getEnv("PORT", "3000"),
		MasterAPIKey:   masterKey,
		DBHost:         getEnv("DB_HOST", "localhost"),
		DBPort:         getEnv("DB_PORT", "5432"),
		DBUser:         getEnv("DB_USER", "root"),
		DBPassword:     getEnv("DB_PASSWORD", "rootpassword"),
		DBName:         getEnv("DB_NAME", "whatsapp_bot"),
		MediaBodyLimit: getEnv("MEDIA_BODY_LIMIT", "25mb"),
		DeviceName:     strings.TrimSpace(getEnv("DEVICE_NAME", "rizumiya")),
		SendDelayMin:   parseSeconds(getEnv("SEND_DELAY_MIN", ""), 5),
		SendDelayMax:   parseSeconds(getEnv("SEND_DELAY_MAX", ""), 15),
	}
}

func getEnv(key, fallback string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return fallback
}

// parseSeconds refuses 0 because sending without a pause defeats the queue.
func parseSeconds(v string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 {
		return fallback
	}
	return n
}

// ParseSize parses values such as "25mb", "512kb" or "1gb" into bytes.
func ParseSize(v string, fallback int) int {
	v = strings.ToLower(strings.TrimSpace(v))
	mult := 1
	switch {
	case strings.HasSuffix(v, "gb"):
		mult, v = 1<<30, strings.TrimSuffix(v, "gb")
	case strings.HasSuffix(v, "mb"):
		mult, v = 1<<20, strings.TrimSuffix(v, "mb")
	case strings.HasSuffix(v, "kb"):
		mult, v = 1<<10, strings.TrimSuffix(v, "kb")
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || n <= 0 {
		return fallback
	}
	return int(n * float64(mult))
}

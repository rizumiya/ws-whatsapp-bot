package config

import (
	"log"
	"os"
	"regexp"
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
	Provisioners   []Provisioner
}

// Provisioner is a key that manages only the sessions whose ID starts with Prefix. Only
// the hash is configured, so the key itself is known to its owner alone.
type Provisioner struct {
	Prefix  string
	KeyHash string // SHA-256, lower-case hex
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
		Provisioners:   ParseProvisioners(getEnv("PROVISIONER_KEYS", "")),
	}
}

func getEnv(key, fallback string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return fallback
}

// The prefix must end in a separator so that "rs-" cannot also cover "rsud".
var provisionerEntry = regexp.MustCompile(`^([a-zA-Z0-9][a-zA-Z0-9_-]*[_-]):([0-9a-fA-F]{64})$`)

// ParseProvisioners reads "prefix:sha256,prefix:sha256". A bad entry is skipped instead of
// stopping the server, because every other session would go down with it.
func ParseProvisioners(v string) []Provisioner {
	var out []Provisioner
	for i, entry := range strings.Split(v, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		m := provisionerEntry.FindStringSubmatch(entry)
		if m == nil {
			log.Printf("PROVISIONER_KEYS entry %d is ignored: expected prefix-:<sha256 of the key in hex>", i+1)
			continue
		}
		out = append(out, Provisioner{Prefix: m[1], KeyHash: strings.ToLower(m[2])})
	}
	return out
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

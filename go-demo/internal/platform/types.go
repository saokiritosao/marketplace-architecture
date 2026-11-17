package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type Channel string

const (
	Push  Channel = "PUSH"
	SMS   Channel = "SMS"
	Email Channel = "EMAIL"
)

const (
	Queued     = "QUEUED"
	Sending    = "SENDING"
	Retry      = "RETRY_WAIT"
	Unknown    = "UNKNOWN"
	Accepted   = "PROVIDER_ACCEPTED"
	Failed     = "EXHAUSTED"
	Expired    = "EXPIRED"
	Suppressed = "SUPPRESSED"
)

type Request struct {
	SourceSystem      string    `json:"source_system"`
	IdempotencyKey    string    `json:"idempotency_key"`
	UserID            string    `json:"user_id"`
	Type              string    `json:"type"`
	EventType         string    `json:"event_type"`
	Message           string    `json:"message"`
	PreferredChannels []Channel `json:"preferred_channels"`
	ExpiresAt         time.Time `json:"expires_at"`
}

type Attempt struct {
	Number      int       `json:"number"`
	Channel     Channel   `json:"channel"`
	ProviderKey string    `json:"provider_key"`
	Outcome     string    `json:"outcome"`
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at,omitempty"`
}

type Notification struct {
	ID             string    `json:"notification_id"`
	Request        Request   `json:"request"`
	PayloadHash    string    `json:"-"`
	Status         string    `json:"status"`
	Channels       []Channel `json:"allowed_channels"`
	CurrentChannel int       `json:"-"`
	Retries        int       `json:"-"`
	NextActionAt   time.Time `json:"next_action_at"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	DuplicateRisk  bool      `json:"duplicate_risk"`
	Attempts       []Attempt `json:"channel_attempts"`
}

type Preferences struct {
	UserID         string           `json:"user_id"`
	MarketingOptIn bool             `json:"marketing_opt_in"`
	ServiceOptIn   bool             `json:"service_opt_in"`
	Disabled       map[Channel]bool `json:"disabled_channels"`
}

func DefaultPreferences(userID string) Preferences {
	return Preferences{UserID: userID, ServiceOptIn: true, Disabled: map[Channel]bool{}}
}

func Validate(req Request) error {
	if len(req.SourceSystem) == 0 || len(req.SourceSystem) > 64 || len(req.IdempotencyKey) == 0 || len(req.IdempotencyKey) > 128 || len(req.UserID) == 0 || len(req.UserID) > 128 || len(req.EventType) == 0 || len(req.EventType) > 64 {
		return errors.New("invalid identifying fields")
	}
	if req.Type != "TRANSACTIONAL" && req.Type != "SERVICE" && req.Type != "MARKETING" {
		return errors.New("type must be TRANSACTIONAL, SERVICE or MARKETING")
	}
	if len(req.Message) == 0 || len(req.Message) > 512 {
		return errors.New("message must contain 1..512 bytes")
	}
	if len(req.PreferredChannels) > 3 {
		return errors.New("too many channels")
	}
	used := make(map[Channel]bool)
	for _, ch := range req.PreferredChannels {
		if ch != Push && ch != SMS && ch != Email {
			return fmt.Errorf("unsupported channel %q", ch)
		}
		if used[ch] {
			return errors.New("channels must not repeat")
		}
		used[ch] = true
	}
	if !req.ExpiresAt.IsZero() && req.ExpiresAt.Before(time.Now()) {
		return errors.New("expires_at is in the past")
	}
	for _, value := range []string{req.SourceSystem, req.IdempotencyKey, req.UserID, req.EventType} {
		if strings.TrimSpace(value) != value || strings.TrimSpace(value) == "" {
			return errors.New("identifying fields cannot be whitespace")
		}
	}
	return nil
}

func HashRequest(req Request) string {
	b, _ := json.Marshal(req)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func AllowedChannels(req Request, prefs Preferences) []Channel {
	candidates := req.PreferredChannels
	if len(candidates) == 0 {
		candidates = []Channel{Push, SMS, Email}
	}
	if req.Type == "MARKETING" && !prefs.MarketingOptIn {
		return nil
	}
	if req.Type == "SERVICE" && !prefs.ServiceOptIn {
		return nil
	}
	out := make([]Channel, 0, len(candidates))
	for _, ch := range candidates {
		if req.Type == "TRANSACTIONAL" || !prefs.Disabled[ch] {
			out = append(out, ch)
		}
	}
	return out
}

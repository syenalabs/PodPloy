package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Webhook posts a JSON message to a chat webhook. The body carries both
// "text" (Slack, Mattermost, Google Chat, Rocket.Chat) and "content"
// (Discord), so one URL from any of them works.
type Webhook struct {
	URL    string
	Client *http.Client
}

// ValidWebhookURL accepts only HTTPS URLs without embedded credentials.
func ValidWebhookURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && len(raw) < 2048
}

func (w Webhook) Send(ctx context.Context, message string) error {
	if !ValidWebhookURL(w.URL) {
		return fmt.Errorf("webhook URL must be an https:// URL")
	}
	body, _ := json.Marshal(map[string]string{"text": message, "content": message})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "PodPloy")
	client := w.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("webhook returned %s: %s", resp.Status, bytes.TrimSpace(b))
	}
	return nil
}

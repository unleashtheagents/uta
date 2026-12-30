package trackers

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/redact"
)

const (
	// SlackReplayWindow is the maximum allowed clock skew/age for inbound
	// Slack webhook and slash-command signatures.
	SlackReplayWindow = 5 * time.Minute

	// SlackTimestampHeader is the HTTP header carrying the Unix epoch seconds
	// timestamp signed by Slack.
	SlackTimestampHeader = "X-Slack-Request-Timestamp"

	// SlackSignatureHeader is the HTTP header carrying the v0=<hex> HMAC-SHA256
	// signature computed by Slack.
	SlackSignatureHeader = "X-Slack-Signature"
)

var (
	// ErrSlackInvalidSignature is returned when the Slack HMAC-SHA256 check fails.
	ErrSlackInvalidSignature = errors.New("slack: invalid request signature")

	// ErrSlackReplayExpired is returned when X-Slack-Request-Timestamp is outside
	// the 5-minute replay protection window.
	ErrSlackReplayExpired = errors.New("slack: request timestamp outside 5m replay window")
)

// ComputeSlackSignature computes Slack's v0=<hex> HMAC-SHA256 signature over
// "v0:<timestamp>:<body>".
func ComputeSlackSignature(signingSecret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(signingSecret))
	mac.Write([]byte("v0:"))
	mac.Write([]byte(strings.TrimSpace(timestamp)))
	mac.Write([]byte(":"))
	mac.Write(body)
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifySlackSignature verifies an inbound Slack webhook or slash-command
// signature using constant-time HMAC-SHA256 comparison and a strict 5-minute
// replay-window check against now.
func VerifySlackSignature(signingSecret, timestamp, sigHeader string, body []byte, now time.Time) error {
	if strings.TrimSpace(signingSecret) == "" {
		return fmt.Errorf("slack webhook: %w: SLACK_SIGNING_SECRET is empty", ErrAuthMissing)
	}
	tsStr := strings.TrimSpace(timestamp)
	if tsStr == "" {
		return fmt.Errorf("%w: missing timestamp", ErrSlackReplayExpired)
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: invalid timestamp %q", ErrSlackReplayExpired, tsStr)
	}
	if now.IsZero() {
		now = time.Now()
	}
	delta := now.Sub(time.Unix(ts, 0))
	if delta < 0 {
		delta = -delta
	}
	if delta > SlackReplayWindow {
		return fmt.Errorf("%w: delta=%s", ErrSlackReplayExpired, delta.Round(time.Second))
	}

	sig := strings.TrimSpace(sigHeader)
	if !strings.HasPrefix(sig, "v0=") || len(sig) != 3+64 {
		return ErrSlackInvalidSignature
	}
	expected := ComputeSlackSignature(signingSecret, tsStr, body)
	if !hmac.Equal([]byte(expected), []byte(sig)) {
		return ErrSlackInvalidSignature
	}
	return nil
}

// ParseSlackCommand parses an inbound Slack slash-command payload
// (application/x-www-form-urlencoded or JSON event callback) into a WorkItem
// whose Body is secret-redacted and wrapped with OWASP ASI01 FenceWorkItem.
func ParseSlackCommand(body []byte) (*WorkItem, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("slack command: %w: empty payload", ErrInvalidRef)
	}

	var (
		command     string
		text        string
		userName    string
		userID      string
		channelName string
		channelID   string
		teamID      string
		triggerID   string
		responseURL string
	)

	if trimmed[0] == '{' {
		var ev struct {
			TeamID      string `json:"team_id"`
			EventID     string `json:"event_id"`
			Command     string `json:"command"`
			Text        string `json:"text"`
			UserName    string `json:"user_name"`
			UserID      string `json:"user_id"`
			ChannelName string `json:"channel_name"`
			ChannelID   string `json:"channel_id"`
			TriggerID   string `json:"trigger_id"`
			ResponseURL string `json:"response_url"`
			Event       *struct {
				Text    string `json:"text"`
				User    string `json:"user"`
				Channel string `json:"channel"`
				TS      string `json:"ts"`
			} `json:"event"`
		}
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return nil, fmt.Errorf("slack command: decode JSON payload: %w", err)
		}
		command = strings.TrimSpace(ev.Command)
		text = strings.TrimSpace(ev.Text)
		userName = strings.TrimSpace(ev.UserName)
		userID = strings.TrimSpace(ev.UserID)
		channelName = strings.TrimSpace(ev.ChannelName)
		channelID = strings.TrimSpace(ev.ChannelID)
		teamID = strings.TrimSpace(ev.TeamID)
		triggerID = strings.TrimSpace(ev.TriggerID)
		responseURL = strings.TrimSpace(ev.ResponseURL)
		if ev.Event != nil {
			if text == "" {
				text = strings.TrimSpace(ev.Event.Text)
			}
			if userID == "" {
				userID = strings.TrimSpace(ev.Event.User)
			}
			if channelID == "" {
				channelID = strings.TrimSpace(ev.Event.Channel)
			}
			if triggerID == "" {
				triggerID = strings.TrimSpace(ev.EventID)
			}
			if triggerID == "" {
				triggerID = strings.TrimSpace(ev.Event.TS)
			}
		}
	} else {
		vals, err := url.ParseQuery(string(trimmed))
		if err != nil {
			return nil, fmt.Errorf("slack command: parse form payload: %w", err)
		}
		command = strings.TrimSpace(vals.Get("command"))
		text = strings.TrimSpace(vals.Get("text"))
		userName = strings.TrimSpace(vals.Get("user_name"))
		userID = strings.TrimSpace(vals.Get("user_id"))
		channelName = strings.TrimSpace(vals.Get("channel_name"))
		channelID = strings.TrimSpace(vals.Get("channel_id"))
		teamID = strings.TrimSpace(vals.Get("team_id"))
		triggerID = strings.TrimSpace(vals.Get("trigger_id"))
		responseURL = strings.TrimSpace(vals.Get("response_url"))
	}

	if text == "" && command == "" {
		return nil, fmt.Errorf("slack command: %w: missing command and text", ErrInvalidRef)
	}

	redactedText, _ := redact.String(text)
	redactedCmd, _ := redact.String(command)

	author := userName
	if author == "" {
		author = userID
	}
	if author == "" {
		author = "slack-user"
	}

	id := triggerID
	if id == "" {
		sum := sha256.Sum256(trimmed)
		id = hex.EncodeToString(sum[:8])
	}

	refParts := make([]string, 0, 3)
	if teamID != "" {
		refParts = append(refParts, teamID)
	}
	if channelID != "" {
		refParts = append(refParts, channelID)
	} else if channelName != "" {
		refParts = append(refParts, channelName)
	}
	refParts = append(refParts, id)
	ref := strings.Join(refParts, ":")

	title := redactedText
	if redactedCmd != "" {
		if title != "" {
			title = redactedCmd + " " + title
		} else {
			title = redactedCmd
		}
	}
	if nl := strings.IndexAny(title, "\r\n"); nl >= 0 {
		title = title[:nl]
	}
	if len(title) > 120 {
		title = title[:120]
	}

	labels := []string{"slack"}
	if channelName != "" {
		labels = append(labels, "channel:"+channelName)
	}
	if redactedCmd != "" {
		labels = append(labels, "cmd:"+strings.TrimPrefix(redactedCmd, "/"))
	}

	safeURL := ""
	if parsed, err := url.Parse(responseURL); err == nil && parsed.Scheme == "https" && parsed.Host != "" {
		safeURL = responseURL
	}

	rawBody := redactedText
	if rawBody == "" {
		rawBody = redactedCmd
	}

	item := &WorkItem{
		Tracker:   "slack",
		Ref:       ref,
		ID:        id,
		Title:     title,
		Body:      rawBody,
		Author:    author,
		Labels:    labels,
		URL:       safeURL,
		State:     "open",
		UpdatedAt: time.Now().UTC(),
	}
	// Enforce OWASP ASI01 untrusted boundary directly on the returned WorkItem.
	item.Body = FenceWorkItem(item)
	return item, nil
}

// VerifyAndParseSlackCommand verifies the HMAC-SHA256 signature + replay window
// and returns the OWASP ASI01-fenced WorkItem on success.
func VerifyAndParseSlackCommand(signingSecret, timestamp, sigHeader string, body []byte, now time.Time) (*WorkItem, error) {
	if err := VerifySlackSignature(signingSecret, timestamp, sigHeader, body, now); err != nil {
		return nil, err
	}
	return ParseSlackCommand(body)
}

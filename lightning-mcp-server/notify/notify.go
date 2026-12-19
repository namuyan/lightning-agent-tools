// Package notify delivers messages for the human (PROJECT.md §6.5) through
// Telegram, e-mail (SMTP) and a generic webhook (e.g. ntfy), and optionally
// accepts approval commands from one Telegram chat.
//
// It runs as the executor user (`notify watch`): the bot token and the
// approval path are therefore invisible to the agent.
package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is notify.yaml (keep it 0400, owned by the executor user).
type Config struct {
	MinSeverity string    `yaml:"min_severity"` // info | warning | critical
	Telegram    *Telegram `yaml:"telegram"`
	SMTP        *SMTP     `yaml:"smtp"`
	Webhook     *Webhook  `yaml:"webhook"`
}

// Telegram settings. Commands enables /approve, /reject, /halt, /list.
type Telegram struct {
	BotToken string `yaml:"bot_token"`
	ChatID   int64  `yaml:"chat_id"`
	Commands bool   `yaml:"commands"`
	APIBase  string `yaml:"api_base"` // default https://api.telegram.org
}

// SMTP settings. TLS is "starttls" (default, port 587) or "implicit" (465).
type SMTP struct {
	Host     string   `yaml:"host"`
	Port     int      `yaml:"port"`
	Username string   `yaml:"username"`
	Password string   `yaml:"password"`
	From     string   `yaml:"from"`
	To       []string `yaml:"to"`
	TLS      string   `yaml:"tls"`
}

// Webhook posts "subject\n\nbody" as text/plain (ntfy-compatible: the
// subject also goes into the Title header).
type Webhook struct {
	URL     string            `yaml:"url"`
	Headers map[string]string `yaml:"headers"`
}

// Load reads notify.yaml.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Telegram == nil && c.SMTP == nil && c.Webhook == nil {
		return nil, fmt.Errorf("%s: configure at least one of telegram, smtp, webhook", path)
	}
	return &c, nil
}

// Message is one notification.
type Message struct {
	Severity string
	Subject  string
	Body     string
	// ProposalID marks an "approval needed" message: on Telegram (with
	// commands enabled) it gets approve/reject buttons.
	ProposalID string
}

func rank(s string) int {
	switch s {
	case "critical":
		return 2
	case "warning":
		return 1
	}
	return 0
}

// Notifier sends messages to every configured channel.
type Notifier struct {
	C    *Config
	HTTP *http.Client
}

// New creates a notifier.
func New(c *Config) *Notifier {
	return &Notifier{C: c, HTTP: &http.Client{Timeout: 40 * time.Second}}
}

// Send delivers m to all channels; it returns the joined errors.
func (n *Notifier) Send(ctx context.Context, m Message) error {
	if rank(m.Severity) < rank(n.C.MinSeverity) {
		return nil
	}
	subject := fmt.Sprintf("[lnops %s] %s", strings.ToUpper(m.Severity), m.Subject)
	var errs []error
	if t := n.C.Telegram; t != nil {
		var markup any
		if m.ProposalID != "" && t.Commands {
			markup = approvalKeyboard(m.ProposalID)
		}
		errs = append(errs, n.telegramSendMarkup(ctx, subject+"\n\n"+m.Body, markup))
	}
	if s := n.C.SMTP; s != nil {
		errs = append(errs, s.send(subject, m.Body))
	}
	if w := n.C.Webhook; w != nil {
		errs = append(errs, n.webhook(ctx, w, subject, m.Body))
	}
	return errors.Join(errs...)
}

func (n *Notifier) tgURL(method string) string {
	base := n.C.Telegram.APIBase
	if base == "" {
		base = "https://api.telegram.org"
	}
	return fmt.Sprintf("%s/bot%s/%s", strings.TrimRight(base, "/"), n.C.Telegram.BotToken, method)
}

func (n *Notifier) telegramSend(ctx context.Context, text string) error {
	return n.telegramSendMarkup(ctx, text, nil)
}

func (n *Notifier) telegramSendMarkup(ctx context.Context, text string, markup any) error {
	if len(text) > 4000 {
		text = text[:4000] + "\n…"
	}
	payload := map[string]any{"chat_id": n.C.Telegram.ChatID, "text": text,
		"disable_web_page_preview": true}
	if markup != nil {
		payload["reply_markup"] = markup
	}
	return n.tgCall(ctx, "sendMessage", payload)
}

// tgCall posts one Bot API method with a JSON payload.
func (n *Notifier) tgCall(ctx context.Context, method string, payload map[string]any) error {
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.tgURL(method), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("telegram: %w", redact(err, n.C.Telegram.BotToken))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("telegram %s: HTTP %d: %s", method, resp.StatusCode, b)
	}
	return nil
}

// redact removes the bot token from error messages (URLs contain it).
func redact(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "<token>"))
}

func (s *SMTP) send(subject, body string) error {
	port := s.Port
	if port == 0 {
		port = 587
	}
	addr := net.JoinHostPort(s.Host, strconv.Itoa(port))
	msg := "From: " + s.From + "\r\nTo: " + strings.Join(s.To, ", ") + "\r\nSubject: " + subject +
		"\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n" + strings.ReplaceAll(body, "\n", "\r\n")
	var auth smtp.Auth
	if s.Username != "" {
		auth = smtp.PlainAuth("", s.Username, s.Password, s.Host)
	}
	if s.TLS != "implicit" {
		// SendMail upgrades with STARTTLS when the server offers it, and
		// PlainAuth refuses to send credentials without TLS.
		return smtp.SendMail(addr, auth, s.From, s.To, []byte(msg))
	}
	conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12})
	if err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		return err
	}
	defer c.Close()
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(s.From); err != nil {
		return err
	}
	for _, to := range s.To {
		if err := c.Rcpt(to); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

func (n *Notifier) webhook(ctx context.Context, w *Webhook, subject, body string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, strings.NewReader(subject+"\n\n"+body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Title", subject)
	for k, v := range w.Headers {
		req.Header.Set(k, v)
	}
	resp, err := n.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("webhook: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook: HTTP %d", resp.StatusCode)
	}
	return nil
}

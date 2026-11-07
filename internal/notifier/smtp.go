package notifier

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// smtpSender returns an SMTP sender when a host and at least one recipient are
// configured. Port 465 uses implicit TLS; other ports try STARTTLS when the
// server advertises it (matching the legacy Node behaviour).
func smtpSender(c config.NotifierConfig) (sender, bool) {
	host := strings.TrimSpace(c.SMTPHost)
	recipients := splitRecipients(c.SMTPTo)
	if host == "" || len(recipients) == 0 {
		return sender{}, false
	}
	return sender{"smtp", func(ctx context.Context, _ *http.Client, m message) error {
		return sendSMTP(ctx, c, recipients, m)
	}}, true
}

func splitRecipients(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' || r == '\n' })
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func sendSMTP(ctx context.Context, c config.NotifierConfig, recipients []string, m message) error {
	host := strings.TrimSpace(c.SMTPHost)
	port := c.SMTPPort
	if port == 0 {
		if c.SMTPSecure {
			port = 465
		} else {
			port = 587
		}
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	from := strings.TrimSpace(c.SMTPFrom)
	if from == "" {
		from = c.SMTPUser
	}
	if from == "" {
		return fmt.Errorf("smtp: smtpFrom or smtpUser is required")
	}
	tlsCfg := &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: c.SMTPInsecure, //nolint:gosec // opt-in for self-signed relays
		MinVersion:         tls.VersionTLS12,
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var (
		conn *tls.Conn
		cc   net.Conn
		err  error
	)
	var client *smtp.Client
	if c.SMTPSecure {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
		if err != nil {
			return fmt.Errorf("smtp dial: %w", err)
		}
		client, err = smtp.NewClient(conn, host)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("smtp client: %w", err)
		}
	} else {
		cc, err = dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("smtp dial: %w", err)
		}
		client, err = smtp.NewClient(cc, host)
		if err != nil {
			_ = cc.Close()
			return fmt.Errorf("smtp client: %w", err)
		}
		if ok, _ := client.Extension("STARTTLS"); ok {
			if terr := client.StartTLS(tlsCfg); terr != nil {
				_ = client.Close()
				return fmt.Errorf("smtp starttls: %w", terr)
			}
		}
	}
	defer client.Close()

	if c.SMTPUser != "" {
		auth := smtp.PlainAuth("", c.SMTPUser, c.SMTPPass, host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}
	if err := client.Mail(extractAddress(from)); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	for _, rcpt := range recipients {
		if err := client.Rcpt(extractAddress(rcpt)); err != nil {
			return fmt.Errorf("smtp rcpt %s: %w", rcpt, err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := w.Write(buildEmail(c, recipients, m, time.Now())); err != nil {
		_ = w.Close()
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data: %w", err)
	}
	_ = client.Quit()
	return nil
}

// buildEmail renders an RFC 5322 message with a UTF-8 subject and a base64
// body so Chinese text survives strict relays.
func buildEmail(c config.NotifierConfig, recipients []string, m message, now time.Time) []byte {
	from := strings.TrimSpace(c.SMTPFrom)
	if from == "" {
		from = c.SMTPUser
	}
	fromHeader := from
	if name := strings.TrimSpace(c.SMTPFromName); name != "" {
		if parsed, err := mail.ParseAddress(from); err == nil {
			fromHeader = (&mail.Address{Name: name, Address: parsed.Address}).String()
		} else {
			fromHeader = (&mail.Address{Name: name, Address: from}).String()
		}
	}
	subject := mime.BEncoding.Encode("UTF-8", m.title)
	if subject == "" {
		subject = "CC Team"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", fromHeader)
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(recipients, ", "))
	fmt.Fprintf(&b, "Subject: %s\r\n", subject)
	fmt.Fprintf(&b, "Date: %s\r\n", now.Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%d.cc-team@%s>\r\n", now.UnixNano(), sanitizeHost(c.SMTPHost))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(m.body()))
	for len(enc) > 76 {
		b.WriteString(enc[:76])
		b.WriteString("\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc)
	b.WriteString("\r\n")
	return []byte(b.String())
}

// extractAddress returns the bare address from "Name <a@b>" or the input.
func extractAddress(value string) string {
	if parsed, err := mail.ParseAddress(value); err == nil {
		return parsed.Address
	}
	return strings.TrimSpace(value)
}

func sanitizeHost(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return "localhost"
	}
	return strings.NewReplacer(" ", "", "\t", "", "\r", "", "\n", "").Replace(host)
}

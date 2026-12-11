// Package mailer sends transactional email over SMTP using only the Go
// standard library (net/smtp + crypto/tls). It supports STARTTLS on the
// submission port (587) and implicit TLS on port 465. Passwords are supplied
// by the composition root, which resolves them from the environment.
package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/smtp"
	"strconv"
	"strings"
)

// SMTP is a minimal SMTP sender. The zero port defaults to 587.
type SMTP struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
}

// NewSMTP validates and builds an SMTP sender.
func NewSMTP(host string, port int, username, password, from string) (*SMTP, error) {
	host = strings.TrimSpace(host)
	from = strings.TrimSpace(from)
	if host == "" {
		return nil, errors.New("mailer: host is required")
	}
	if from == "" {
		return nil, errors.New("mailer: from address is required")
	}
	if port == 0 {
		port = 587
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("mailer: invalid port %d", port)
	}
	return &SMTP{Host: host, Port: port, Username: username, Password: password, From: from}, nil
}

// Send delivers one plain-text message. It satisfies the auth.Mailer shape:
//
//	Send(ctx, to, subject, body string) error
//
// The context is honored best-effort: delivery runs in a goroutine so a
// cancelled context returns promptly instead of blocking on the socket.
func (s *SMTP) Send(ctx context.Context, to, subject, body string) error {
	message := BuildMessage(s.From, to, subject, body)
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.send(message, to)
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *SMTP) send(message, to string) error {
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	var auth smtp.Auth
	if s.Username != "" {
		auth = smtp.PlainAuth("", s.Username, s.Password, s.Host)
	}

	if s.Port == 465 {
		// Implicit TLS (smtps): wrap the connection before speaking SMTP.
		conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12})
		if err != nil {
			return err
		}
		client, err := smtp.NewClient(conn, s.Host)
		if err != nil {
			_ = conn.Close()
			return err
		}
		defer func() { _ = client.Close() }()
		if auth != nil {
			if err := client.Auth(auth); err != nil {
				return err
			}
		}
		return deliver(client, s.From, to, message)
	}

	// Submission port: smtp.SendMail upgrades to STARTTLS when advertised.
	return smtp.SendMail(addr, auth, s.From, []string{to}, []byte(message))
}

func deliver(client *smtp.Client, from, to, message string) error {
	if err := client.Mail(from); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := io.WriteString(writer, message); err != nil {
		return err
	}
	return writer.Close()
}

// BuildMessage renders a minimal RFC 5322 plain-text message.
func BuildMessage(from, to, subject, body string) string {
	var b strings.Builder
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("Subject: " + subject + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("\r\n")
	b.WriteString(strings.TrimRight(body, "\r\n"))
	b.WriteString("\r\n")
	return b.String()
}

package notify

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

type Email struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
	To       string
}

// Send uses implicit TLS on port 465 and requires STARTTLS on other ports.
// It never deliberately falls back to an unencrypted SMTP session.
func (e Email) Send(subject, body string) error {
	if e.Host == "" || e.Port < 1 || e.Port > 65535 || e.From == "" || e.To == "" {
		return fmt.Errorf("SMTP host, port, sender and recipient are required")
	}
	from, err := mail.ParseAddress(e.From)
	if err != nil {
		return fmt.Errorf("invalid SMTP sender: %w", err)
	}
	to, err := mail.ParseAddress(e.To)
	if err != nil {
		return fmt.Errorf("invalid SMTP recipient: %w", err)
	}
	addr := net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
	var conn net.Conn
	if e.Port == 465 {
		conn, err = tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", addr, &tls.Config{MinVersion: tls.VersionTLS12, ServerName: e.Host})
	} else {
		conn, err = net.DialTimeout("tcp", addr, 10*time.Second)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	client, err := smtp.NewClient(conn, e.Host)
	if err != nil {
		return err
	}
	defer client.Close()
	if e.Port != 465 {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return fmt.Errorf("SMTP server does not advertise STARTTLS; refusing plaintext delivery")
		}
		if err = client.StartTLS(&tls.Config{MinVersion: tls.VersionTLS12, ServerName: e.Host}); err != nil {
			return err
		}
	}
	if e.Username != "" {
		if err = client.Auth(smtp.PlainAuth("", e.Username, e.Password, e.Host)); err != nil {
			return err
		}
	}
	if err = client.Mail(from.Address); err != nil {
		return err
	}
	if err = client.Rcpt(to.Address); err != nil {
		return err
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	message := []byte("From: " + from.String() + "\r\nTo: " + to.String() + "\r\nSubject: " + strings.ReplaceAll(strings.ReplaceAll(subject, "\r", ""), "\n", "") + "\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n" + body + "\r\n")
	if _, err = w.Write(message); err != nil {
		_ = w.Close()
		return err
	}
	if err = w.Close(); err != nil {
		return err
	}
	return client.Quit()
}

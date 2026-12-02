package projects

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"net/url"
	"strings"
	"time"
)

type InvitationMailConfig struct {
	SiteURL  string
	Address  string
	Username string
	Password string
	From     string
}

type projectMail struct {
	to, subject, text, path string
}

func (cfg InvitationMailConfig) invitationMailer() (func(context.Context, projectMail) error, error) {
	host, port, err := net.SplitHostPort(cfg.Address)
	if err != nil || host == "" || port == "" {
		return nil, errors.New("invitation SMTP address must contain host and port")
	}
	from, ok := normalizeInviteEmail(cfg.From)
	if !ok || (cfg.Username == "") != (cfg.Password == "") {
		return nil, errors.New("invalid SMTP sender or credentials")
	}
	loopback := host == "localhost" || net.ParseIP(host).IsLoopback()
	site, err := url.Parse(cfg.SiteURL)
	if err != nil || site.Host == "" || site.User != nil || site.RawQuery != "" || site.Fragment != "" ||
		(site.Path != "" && site.Path != "/") || (site.Scheme != "https" && (site.Scheme != "http" || !loopback)) {
		return nil, errors.New("invitation public URL must be an HTTPS origin")
	}
	site.Path = ""
	return func(ctx context.Context, message projectMail) error {
		to, valid := normalizeInviteEmail(message.to)
		if !valid {
			return errors.New("invalid mail recipient")
		}
		if message.path != "" {
			message.text += "\r\n\r\n" + site.String() + message.path
		}
		body, err := buildProjectMail(from, to, message)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		dialer := &net.Dialer{}
		tlsConfig := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
		var conn net.Conn
		if port == "465" {
			conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsConfig}).DialContext(ctx, "tcp", cfg.Address)
		} else {
			conn, err = dialer.DialContext(ctx, "tcp", cfg.Address)
		}
		if err != nil {
			return err
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stop()
		client, err := smtp.NewClient(conn, host)
		if err != nil {
			return err
		}
		defer client.Close()
		if port != "465" {
			if supported, _ := client.Extension("STARTTLS"); supported {
				if err := client.StartTLS(tlsConfig); err != nil {
					return err
				}
			} else if !loopback || cfg.Username != "" {
				return errors.New("invitation SMTP relay must support TLS")
			}
		}
		if cfg.Username != "" {
			if err := client.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, host)); err != nil {
				return err
			}
		}
		if err := client.Mail(from); err != nil {
			return err
		}
		if err := client.Rcpt(to); err != nil {
			return err
		}
		data, err := client.Data()
		if err != nil {
			return err
		}
		if _, err := data.Write(body); err != nil {
			return err
		}
		if err := data.Close(); err != nil {
			return err
		}
		// Closing the completed DATA transaction confirmed delivery. A server
		// going away before QUIT does not require a duplicate delivery.
		_ = client.Quit()
		return nil
	}, nil
}

func buildProjectMail(from, to string, mail projectMail) ([]byte, error) {
	var message bytes.Buffer
	_, _ = fmt.Fprintf(&message, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", from, to, oneLine(mail.subject))
	encoder := quotedprintable.NewWriter(&message)
	if _, err := fmt.Fprint(encoder, mail.text+"\r\n"); err != nil {
		return nil, err
	}
	return message.Bytes(), encoder.Close()
}

func oneLine(text string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(text)
}

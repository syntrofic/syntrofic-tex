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

func (cfg InvitationMailConfig) invitationMailer() (func(context.Context, string, string, string) error, error) {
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
	return func(ctx context.Context, to, projectName, invitePath string) error {
		body, err := invitationMessage(from, to, projectName, site.String()+invitePath)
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

func invitationMessage(from, to, projectName, link string) ([]byte, error) {
	var message bytes.Buffer
	_, _ = fmt.Fprintf(&message, "From: %s\r\nTo: %s\r\nSubject: Syntrofic TeX project invitation\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n", from, to)
	encoder := quotedprintable.NewWriter(&message)
	name := strings.ReplaceAll(strings.ReplaceAll(projectName, "\r", " "), "\n", " ")
	if _, err := fmt.Fprintf(encoder, "You have been invited to join %s on Syntrofic TeX.\r\n\r\n%s\r\n", name, link); err != nil {
		return nil, err
	}
	return message.Bytes(), encoder.Close()
}

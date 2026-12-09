//go:build integration

// Command smtpsink is the mail relay of the password reset test of
// test/integration (PLAN Goal W): a static program that TestResettingAPassword
// builds and runs in the distroless base image of the product, beside a
// four-node cluster.
//
// It speaks just enough SMTP to take a message - EHLO, STARTTLS, AUTH PLAIN,
// MAIL, RCPT, DATA, QUIT - and requires STARTTLS, with a certificate the test
// made, before AUTH or MAIL. Each message it takes is appended to a file as
// one line of JSON - the recipient and the data - before it answers 250, so
// the test reads it with the engine's copy. AUTH takes the one user name and
// password SINK_USER and SINK_PASSWORD name, and nothing else.
//
//	smtpsink -addr :2525 -cert tls.pem -key tls.key -messages /tmp/mail.jsonl
package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

type sink struct {
	tls      *tls.Config
	file     string
	user     string
	password string
	mu       sync.Mutex
}

func main() {
	addr := flag.String("addr", ":2525", "where to listen")
	certFile := flag.String("cert", "", "the certificate, PEM")
	keyFile := flag.String("key", "", "its key, PEM")
	messages := flag.String("messages", "/tmp/mail.jsonl", "where messages are kept")
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
	if err != nil {
		logger.Error("certificate", slog.Any("error", err))
		os.Exit(1)
	}
	s := &sink{
		tls:  &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		file: *messages, user: os.Getenv("SINK_USER"), password: os.Getenv("SINK_PASSWORD"),
	}
	var listen net.ListenConfig
	listener, err := listen.Listen(context.Background(), "tcp", *addr)
	if err != nil {
		logger.Error("listen", slog.Any("error", err))
		os.Exit(1)
	}
	logger.Info("smtpsink listening", slog.String("addr", *addr))
	for {
		conn, err := listener.Accept()
		if err != nil {
			logger.Error("accept", slog.Any("error", err))
			os.Exit(1)
		}
		go s.serve(conn, logger)
	}
}

func (s *sink) serve(conn net.Conn, logger *slog.Logger) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	r := bufio.NewReader(conn)
	say := func(line string) { _, _ = fmt.Fprintf(conn, "%s\r\n", line) }
	say("220 smtpsink")
	secured, authed := false, false
	var to string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			say("500 empty")
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "EHLO", "HELO":
			say("250-smtpsink")
			if !secured {
				say("250-STARTTLS")
			}
			say("250 AUTH PLAIN")
		case "STARTTLS":
			say("220 go ahead")
			upgraded := tls.Server(conn, s.tls)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := upgraded.HandshakeContext(ctx)
			cancel()
			if err != nil {
				logger.Warn("handshake", slog.Any("error", err))
				return
			}
			conn, r, secured = upgraded, bufio.NewReader(upgraded), true
		case "AUTH":
			if !secured || len(fields) != 3 || !strings.EqualFold(fields[1], "PLAIN") {
				say("530 STARTTLS first")
				continue
			}
			decoded, _ := base64.StdEncoding.DecodeString(fields[2])
			parts := strings.Split(string(decoded), "\x00")
			if len(parts) != 3 || subtle.ConstantTimeCompare([]byte(parts[1]), []byte(s.user)) != 1 ||
				subtle.ConstantTimeCompare([]byte(parts[2]), []byte(s.password)) != 1 {
				say("535 no")
				continue
			}
			authed = true
			say("235 ok")
		case "MAIL":
			if !secured || !authed {
				say("530 authenticate first")
				continue
			}
			say("250 ok")
		case "RCPT":
			to = strings.Trim(strings.TrimSpace(line[strings.Index(line, ":")+1:]), "<>")
			say("250 ok")
		case "DATA":
			say("354 go on")
			var data strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				data.WriteString(strings.TrimPrefix(l, "."))
			}
			if err := s.keep(to, data.String()); err != nil {
				say("451 not kept")
				continue
			}
			say("250 queued")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("502 no")
		}
	}
}

func (s *sink) keep(to, data string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	line, err := json.Marshal(map[string]string{"to": to, "data": data})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

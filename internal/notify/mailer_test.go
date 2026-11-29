package notify

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestSendDeadlineBoundsStalledRelay(t *testing.T) {
	ln := listenLocal(t)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		time.Sleep(5 * time.Second) // never greet; the client deadline must win
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	m := &Mailer{host: "127.0.0.1", port: port, from: "qt@example.test", timeout: 300 * time.Millisecond}
	start := time.Now()
	err := m.Send("user@example.test", "subject", "body")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("stalled SMTP greeting must return an error so DeliverOnce can back off")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("send blocked for %s; deadline did not fire", elapsed)
	}
}

func TestImplicitTLSDeadlineAndClientHello(t *testing.T) {
	ln := listenLocal(t)
	first := make(chan byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 1)
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(c, buf); err == nil {
			first <- buf[0]
		}
		time.Sleep(5 * time.Second)
	}()
	m := &Mailer{host: "127.0.0.1", from: "qt@example.test", timeout: 300 * time.Millisecond}
	start := time.Now()
	err := m.sendImplicitTLS(ln.Addr().String(), "user@example.test", "msg")
	if err == nil {
		t.Fatal("stalled implicit TLS handshake must return an error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("implicit TLS dial blocked for %s", time.Since(start))
	}
	select {
	case b := <-first:
		if b != 0x16 {
			t.Fatalf("first byte %#x, want TLS ClientHello 0x16", b)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server never saw a ClientHello")
	}
}

func TestSTARTTLSOnSubmissionPort(t *testing.T) {
	ln := listenLocal(t)
	saw := make(chan struct{}, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		fmt.Fprintf(c, "220 localhost ESMTP\r\n")
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			switch {
			case strings.HasPrefix(strings.ToUpper(line), "EHLO"), strings.HasPrefix(strings.ToUpper(line), "HELO"):
				fmt.Fprintf(c, "250-localhost\r\n250-STARTTLS\r\n250 HELP\r\n")
			case strings.HasPrefix(strings.ToUpper(line), "STARTTLS"):
				saw <- struct{}{}
				return
			default:
				fmt.Fprintf(c, "250 OK\r\n")
			}
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	m := &Mailer{host: "127.0.0.1", port: port, from: "qt@example.test", timeout: time.Second}
	if err := m.Send("user@example.test", "subject", "body"); err == nil {
		t.Fatal("STARTTLS against a peer that drops the handshake must fail")
	}
	select {
	case <-saw:
	case <-time.After(2 * time.Second):
		t.Fatal("non-465 send did not issue STARTTLS")
	}
}

func TestSendFailsWithoutSTARTTLSWhenAuthConfigured(t *testing.T) {
	ln := listenLocal(t)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		readPlainSMTP(c)
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	m := &Mailer{host: "127.0.0.1", port: port, from: "qt@example.test",
		user: "smtp-user", pass: "secret", timeout: 2 * time.Second}
	if err := m.Send("user@example.test", "subj", "body"); err == nil {
		t.Fatal("authenticated SMTP without STARTTLS must fail")
	} else if !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSendPlainWhenSTARTTLSAbsent(t *testing.T) {
	ln := listenLocal(t)
	type transcript struct{ data, cmds string }
	got := make(chan transcript, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		data, cmds := readPlainSMTP(c)
		got <- transcript{data, cmds}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	m := &Mailer{host: "127.0.0.1", port: port, from: "qt@example.test", timeout: 2 * time.Second}
	if err := m.Send("user@example.test", "Printer down", "second floor"); err != nil {
		t.Fatalf("plaintext SMTP: %v", err)
	}
	select {
	case msg := <-got:
		if !strings.Contains(msg.data, "Subject: Printer down") || !strings.Contains(msg.data, "second floor") {
			t.Fatalf("relay did not receive the message:\n%s", msg.data)
		}
		if strings.Contains(strings.ToUpper(msg.cmds), "STARTTLS") {
			t.Fatalf("client issued STARTTLS to a server that did not advertise it:\n%s", msg.cmds)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relay never finished the SMTP dialogue")
	}
}

func TestBuildMessageStripsSubjectNewlines(t *testing.T) {
	msg := buildMessage("qt@example.test", "user@example.test", "Safe\r\nBcc: attacker@example.test", "body")
	if strings.Contains(msg, "\r\nBcc:") || strings.Contains(msg, "\nBcc:") {
		t.Fatalf("subject injected an SMTP header:\n%s", msg)
	}
	if !strings.Contains(msg, "Subject: Safe  Bcc: attacker@example.test\r\n") {
		t.Fatalf("sanitized subject missing from message:\n%s", msg)
	}
}

func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func readPlainSMTP(conn net.Conn) (data, cmds string) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	fmt.Fprintf(conn, "220 localhost ESMTP\r\n")
	var body, commands strings.Builder
	inData := false
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return body.String(), commands.String()
		}
		if inData {
			if line == ".\r\n" {
				fmt.Fprintf(conn, "250 OK\r\n")
				inData = false
				continue
			}
			body.WriteString(line)
			continue
		}
		commands.WriteString(line)
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			fmt.Fprintf(conn, "250-localhost\r\n250 HELP\r\n")
		case strings.HasPrefix(upper, "DATA"):
			fmt.Fprintf(conn, "354 Go\r\n")
			inData = true
		case strings.HasPrefix(upper, "QUIT"):
			fmt.Fprintf(conn, "221 Bye\r\n")
			return body.String(), commands.String()
		default:
			fmt.Fprintf(conn, "250 OK\r\n")
		}
	}
}

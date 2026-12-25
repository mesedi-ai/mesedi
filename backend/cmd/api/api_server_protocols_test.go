package main

// Which HTTP versions this binary's server speaks. A request the
// memory budget stops has its connection ended with its answer, which
// harms no other request only while a connection carries one request
// at a time, so the server speaks HTTP/1 and says so itself
// (newAPIServer).

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// protocolProbeHandler is one route behind this binary's outer chain;
// its answer names the protocol the request arrived in.
func protocolProbeHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprintf(w, "served as %s", r.Proto)
	})
	return rootHandlerFor(quietDevLogger(), mux)
}

func TestTheServerIsBuiltToSpeakHTTP1Only(t *testing.T) {
	h := protocolProbeHandler()
	srv := newAPIServer(":8080", h)
	if srv.Addr != ":8080" {
		t.Errorf("Addr = %q, want :8080", srv.Addr)
	}
	if srv.Handler == nil {
		t.Error("the server has no handler")
	}
	if srv.ReadHeaderTimeout != 5*time.Second {
		t.Errorf("ReadHeaderTimeout = %s, want 5s", srv.ReadHeaderTimeout)
	}
	if srv.Protocols == nil {
		t.Fatal("the server does not say which protocols it speaks")
	}
	if !srv.Protocols.HTTP1() || srv.Protocols.HTTP2() || srv.Protocols.UnencryptedHTTP2() {
		t.Errorf("protocols = %s, want HTTP/1 and nothing else", srv.Protocols)
	}
}

// exchange sends raw bytes on a new connection and returns the first
// answer, which has to be an HTTP/1 answer.
func exchange(t *testing.T, addr, raw string) (statusLine string, resp *http.Response, body string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	peek, err := br.Peek(8)
	if err != nil {
		t.Fatalf("no answer to %q: %v", raw, err)
	}
	resp, err = http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("the answer to %q is not an HTTP/1 answer (it begins %q): %v", raw, peek, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.Proto + " " + resp.Status, resp, string(b)
}

func TestOverPlainTCPTheServerSpeaksHTTP1Only(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newAPIServer("", protocolProbeHandler())
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-served
	})
	addr := ln.Addr().String()

	t.Run("HTTP/1.1 is served", func(t *testing.T) {
		line, _, body := exchange(t, addr, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		if line != "HTTP/1.1 200 OK" || body != "served as HTTP/1.1" {
			t.Errorf("got %q %q", line, body)
		}
	})
	t.Run("HTTP/1.0 is served", func(t *testing.T) {
		line, _, body := exchange(t, addr, "GET / HTTP/1.0\r\n\r\n")
		if !strings.HasSuffix(line, " 200 OK") || body != "served as HTTP/1.0" {
			t.Errorf("got %q %q", line, body)
		}
	})
	t.Run("an offer to switch to HTTP/2 is not taken up", func(t *testing.T) {
		line, resp, body := exchange(t, addr,
			"GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQCAAAAAAIAAAAA\r\n\r\n")
		if line != "HTTP/1.1 200 OK" || body != "served as HTTP/1.1" {
			t.Errorf("got %q %q, want the request served as HTTP/1.1", line, body)
		}
		if resp.Header.Get("Upgrade") != "" {
			t.Errorf("the answer offers Upgrade: %q", resp.Header.Get("Upgrade"))
		}
	})
	t.Run("HTTP/2 spoken at once is refused in HTTP/1", func(t *testing.T) {
		line, resp, _ := exchange(t, addr, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
		if resp.StatusCode < 400 || resp.ProtoMajor != 1 {
			t.Errorf("got %q, want an HTTP/1 refusal", line)
		}
	})
	t.Run("a client that speaks only HTTP/2 gets no answer as HTTP/2", func(t *testing.T) {
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		tr := &http.Transport{Protocols: protocols}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
		resp, err := client.Get("http://" + addr + "/")
		if err == nil {
			resp.Body.Close()
			t.Errorf("an HTTP/2 client was answered %s %s, want it to fail", resp.Proto, resp.Status)
		}
	})
}

// Served with TLS, where a Go server speaks HTTP/2 unless it says
// otherwise, to a client that offers HTTP/2 first: the two settle on
// HTTP/1.1.
func TestWithTLSTheServerStillSpeaksHTTP1Only(t *testing.T) {
	// A certificate to serve with, borrowed from a test server.
	lender := httptest.NewTLSServer(http.NotFoundHandler())
	certificate := lender.TLS.Certificates[0]
	lender.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newAPIServer("", protocolProbeHandler())
	srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{certificate}}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = srv.ServeTLS(ln, "", "")
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-served
	})

	offer := &tls.Config{
		InsecureSkipVerify: true, // the test's own certificate
		NextProtos:         []string{"h2", "http/1.1"},
	}
	conn, err := tls.Dial("tcp", ln.Addr().String(), offer)
	if err != nil {
		t.Fatal(err)
	}
	agreed := conn.ConnectionState().NegotiatedProtocol
	_ = conn.Close()
	if agreed == "h2" {
		t.Errorf("offered h2 first, the server agreed to speak %q", agreed)
	}

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, ForceAttemptHTTP2: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	resp, err := client.Get("https://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.ProtoMajor != 1 || string(body) != "served as HTTP/1.1" {
		t.Errorf("served as %s (%q), want HTTP/1.1", resp.Proto, body)
	}
}

package api

// The connection of a request with a compressed body: kept when the
// body was read to its end, and ended with the answer when it was not.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// compressedBody is text compressed as enc says, with the header line
// that declares it.
func compressedBody(t *testing.T, enc, text string) ([]byte, string) {
	t.Helper()
	switch enc {
	case EncodingGzip:
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		if _, err := z.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes(), "Content-Encoding: gzip\r\n"
	case EncodingZstd:
		z, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		return z.EncodeAll([]byte(text), nil), "Content-Encoding: zstd\r\n"
	}
	return []byte(text), ""
}

func TestAConnectionEndsWithTheAnswerToACompressedBodyNotReadToItsEnd(t *testing.T) {
	const text = `{"small":"body"}`
	mux := http.NewServeMux()
	mux.HandleFunc("/refused", func(w http.ResponseWriter, _ *http.Request) { writeUploadMemoryBusy(w) })
	mux.HandleFunc("/silent", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/read", func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(r.Body)
		if err != nil || string(got) != text {
			t.Errorf("the handler read %q %v", got, err)
		}
		if err := r.Context().Err(); err != nil {
			t.Errorf("the request began with its context ended: %v", err)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true}) // any: a JSON answer
	})
	srv := httptest.NewServer(decompressMiddleware()(mux))
	defer srv.Close()

	for _, c := range []struct {
		enc, path string
		status    int
		closes    bool
	}{
		{EncodingGzip, "/refused", http.StatusTooManyRequests, true},
		{EncodingZstd, "/refused", http.StatusTooManyRequests, true},
		{EncodingGzip, "/silent", http.StatusOK, true},
		{EncodingZstd, "/silent", http.StatusOK, true},
		{EncodingGzip, "/read", http.StatusOK, false},
		{EncodingZstd, "/read", http.StatusOK, false},
		{"", "/refused", http.StatusTooManyRequests, false},
	} {
		t.Run(c.enc+c.path, func(t *testing.T) {
			conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			answers := bufio.NewReader(conn)
			send := func(path string) (*http.Response, error) {
				body, declared := compressedBody(t, c.enc, text)
				if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\n%sContent-Length: %d\r\n\r\n%s", path, declared, len(body), body); err != nil {
					return nil, err
				}
				resp, err := http.ReadResponse(answers, nil)
				if err == nil {
					_, err = io.Copy(io.Discard, resp.Body)
				}
				return resp, err
			}
			resp, err := send(c.path)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != c.status || resp.Close != c.closes {
				t.Fatalf("answered %d, connection ends %v; want %d, %v", resp.StatusCode, resp.Close, c.status, c.closes)
			}
			if c.closes {
				if _, err := answers.ReadByte(); err == nil {
					t.Fatal("the connection carried more after its last answer")
				}
				return
			}
			// A connection that is kept carries the next request.
			if resp, err := send("/read"); err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("the next request on the connection: %+v %v", resp, err)
			}
		})
	}
}

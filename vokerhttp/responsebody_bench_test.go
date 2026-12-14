package vokerhttp

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"testing"
)

// BenchmarkBufferedResponseBody measures converting a buffered handler
// response into a Lambda response body, the hot path for every buffered
// (non-streaming) vokerhttp invocation.
func BenchmarkBufferedResponseBody(b *testing.B) {
	payload := bytes.Repeat([]byte("a"), 1<<20)

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))

	for b.Loop() {
		w := newBufferedResponseWriter()
		w.Header().Set("Content-Type", "text/plain")
		if _, err := w.Write(payload); err != nil {
			b.Fatal(err)
		}
		body, isBase64, err := responseBody(w.result())
		if err != nil {
			b.Fatal(err)
		}
		if isBase64 || len(body) != len(payload) {
			b.Fatal("unexpected response body")
		}
	}
}

// TestReadFullBody covers the ContentLength fast path and its fallbacks.
func TestReadFullBody(t *testing.T) {
	t.Run("known length reads in one buffer", func(t *testing.T) {
		w := newBufferedResponseWriter()
		if _, err := w.Write([]byte("hello world")); err != nil {
			t.Fatal(err)
		}
		got, err := readFullBody(w.result())
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hello world" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("unset ContentLength falls back to ReadAll", func(t *testing.T) {
		resp := &http.Response{Body: http.NoBody}
		resp.Body = readCloser{bytes.NewReader([]byte("hand-built"))}
		got, err := readFullBody(resp)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hand-built" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("unknown ContentLength falls back to ReadAll", func(t *testing.T) {
		resp := &http.Response{ContentLength: -1, Body: readCloser{bytes.NewReader([]byte("streamed"))}}
		got, err := readFullBody(resp)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "streamed" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestBufferedBodyAndEncodeBase64String(t *testing.T) {
	t.Run("WriteString and buffered text response", func(t *testing.T) {
		w := newBufferedResponseWriter()
		w.Header().Set("Content-Type", "text/plain")
		n, err := w.WriteString("hello buffered")
		if err != nil || n != len("hello buffered") {
			t.Fatalf("WriteString = (%d, %v)", n, err)
		}
		body, isBase64, err := responseBody(w.result())
		if err != nil {
			t.Fatal(err)
		}
		if isBase64 || body != "hello buffered" {
			t.Fatalf("got (%q, %v)", body, isBase64)
		}
	})

	t.Run("buffered binary response across base64 chunk boundaries", func(t *testing.T) {
		for _, size := range []int{1, 2, 3, 4, 3071, 3072, 3073, 10000} {
			raw := make([]byte, size)
			for i := range raw {
				raw[i] = byte(i * 31)
			}
			w := newBufferedResponseWriter()
			w.Header().Set("Content-Type", "application/octet-stream")
			if _, err := w.Write(raw); err != nil {
				t.Fatal(err)
			}
			body, isBase64, err := responseBody(w.result())
			if err != nil {
				t.Fatalf("size %d: %v", size, err)
			}
			if !isBase64 {
				t.Fatalf("size %d: expected base64", size)
			}
			if got := encodeBase64String(string(raw)); got != body {
				t.Fatalf("size %d: mismatch between encodeBase64String and responseBody", size)
			}
			if want := base64.StdEncoding.EncodeToString(raw); body != want {
				t.Fatalf("size %d: got len %d, want len %d", size, len(body), len(want))
			}
		}
	})

	t.Run("bufferedBody partial read before responseBody", func(t *testing.T) {
		w := newBufferedResponseWriter()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.WriteString("prefix-remainder")
		resp := w.result()
		buf := make([]byte, len("prefix-"))
		if _, err := resp.Body.Read(buf); err != nil {
			t.Fatal(err)
		}
		body, isBase64, err := responseBody(resp)
		if err != nil {
			t.Fatal(err)
		}
		if isBase64 || body != "remainder" {
			t.Fatalf("got (%q, %v)", body, isBase64)
		}
	})
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

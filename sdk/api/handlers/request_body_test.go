package handlers

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestDecodeRequestBody(t *testing.T) {
	raw := []byte(`{"model":"antigravity/gemini-3.8-flash-high","messages":[{"role":"user","content":"test"}]}`)

	t.Run("identity", func(t *testing.T) {
		got, err := decodeRequestBody(raw, "identity", 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatalf("got %s, want %s", got, raw)
		}
	})

	t.Run("gzip", func(t *testing.T) {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		_, _ = w.Write(raw)
		_ = w.Close()

		got, err := decodeRequestBody(buf.Bytes(), "gzip", 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatalf("got %s, want %s", got, raw)
		}
	})

	t.Run("deflate", func(t *testing.T) {
		var buf bytes.Buffer
		w := zlib.NewWriter(&buf)
		_, _ = w.Write(raw)
		_ = w.Close()

		got, err := decodeRequestBody(buf.Bytes(), "deflate", 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatalf("got %s, want %s", got, raw)
		}
	})

	t.Run("zstd", func(t *testing.T) {
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		compressed := enc.EncodeAll(raw, nil)

		got, err := decodeRequestBody(compressed, "zstd", 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatalf("got %s, want %s", got, raw)
		}
	})
}

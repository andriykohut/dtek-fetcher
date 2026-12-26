package store

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStore_WriteAtomicAndServe(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir, []string{"odesa.json", "kyiv-region.json"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	srv := httptest.NewServer(st.Handler())
	defer srv.Close()

	// Before writing, file returns 404.
	resp, err := http.Get(srv.URL + "/odesa.json")
	if err != nil {
		t.Fatalf("GET missing: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 before write, got %d", resp.StatusCode)
	}

	// Write atomically and read over HTTP.
	payload1 := `{"readAt":"2026-12-26T07:20:03Z"}`
	if err := st.WriteAtomic("odesa.json", []byte(payload1)); err != nil {
		t.Fatalf("WriteAtomic 1: %v", err)
	}

	resp, err = http.Get(srv.URL + "/odesa.json")
	if err != nil {
		t.Fatalf("GET odesa.json: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("unexpected Cache-Control: %q", cc)
	}
	gotBytes, err := os.ReadFile(filepath.Join(dir, "odesa.json"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(gotBytes) != payload1 {
		t.Fatalf("got %q, want %q", string(gotBytes), payload1)
	}

	// Overwrite atomically and verify no leftover temp files.
	payload2 := `{"readAt":"2026-12-26T07:25:03Z"}`
	if err := st.WriteAtomic("odesa.json", []byte(payload2)); err != nil {
		t.Fatalf("WriteAtomic 2: %v", err)
	}
	gotBytes, err = os.ReadFile(filepath.Join(dir, "odesa.json"))
	if err != nil {
		t.Fatalf("ReadFile 2: %v", err)
	}
	if string(gotBytes) != payload2 {
		t.Fatalf("got %q, want %q", string(gotBytes), payload2)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "odesa.json" {
		t.Fatalf("expected only odesa.json in dir, got %v", entries)
	}
}

func TestStore_RejectsUnregisteredFilesAndTraversal(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir, []string{"odesa.json"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := st.WriteAtomic("secret.json", []byte("{}")); err == nil {
		t.Fatalf("expected error writing unregistered filename")
	}

	// Create an unrelated file in the directory and confirm HTTP refuses to serve it.
	if err := os.WriteFile(filepath.Join(dir, "secret.json"), []byte("nope"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".tmp-odesa.json-123"), []byte("partial"), 0o600); err != nil {
		t.Fatalf("write tmp: %v", err)
	}

	srv := httptest.NewServer(st.Handler())
	defer srv.Close()

	for _, path := range []string{"/secret.json", "/.tmp-odesa.json-123", "/../odesa.json", "/"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: expected 404, got %d", path, resp.StatusCode)
		}
	}

	// Healthz returns 200.
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz: expected 200, got %d", resp.StatusCode)
	}
}

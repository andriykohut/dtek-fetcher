package store

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Store writes validated JSON files atomically into a directory and serves only
// registered filenames over HTTP.
type Store struct {
	dir     string
	allowed map[string]struct{}
}

// New ensures dir exists and registers the exact filenames that may be written and served.
func New(dir string, allowedFiles []string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir %q: %w", dir, err)
	}
	allowed := make(map[string]struct{}, len(allowedFiles))
	for _, name := range allowedFiles {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("invalid allowed filename %q", name)
		}
		allowed[name] = struct{}{}
	}
	return &Store{dir: dir, allowed: allowed}, nil
}

// WriteAtomic writes data to a temp file in the same directory and renames it
// over filename so concurrent readers never observe partial content.
func (s *Store) WriteAtomic(filename string, data []byte) error {
	if _, ok := s.allowed[filename]; !ok {
		return fmt.Errorf("filename %q is not registered", filename)
	}

	tmp, err := os.CreateTemp(s.dir, ".tmp-"+filename+"-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", filename, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file for %s: %w", filename, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file for %s: %w", filename, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file for %s: %w", filename, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file for %s: %w", filename, err)
	}

	target := filepath.Join(s.dir, filename)
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename temp file to %s: %w", target, err)
	}
	cleanup = false
	return nil
}

// Handler returns a read-only HTTP handler serving registered JSON files and /healthz.
func (s *Store) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte("ok\n"))
			}
			return
		}

		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == r.URL.Path || strings.Contains(name, "/") {
			http.NotFound(w, r)
			return
		}
		if _, ok := s.allowed[name]; !ok {
			http.NotFound(w, r)
			return
		}

		data, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	})
}

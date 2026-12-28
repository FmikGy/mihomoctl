package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mihomoctl/internal/platform"
)

func TestGeoIPRanksSamplesAndFallsBackOnCorruption(t *testing.T) {
	valid := bytes.Repeat([]byte("ab"), geoIPSample)
	var mu sync.Mutex
	var downloads []string
	// Block each sample until all three arrive to check concurrent probing.
	all := make(chan struct{})
	var count int
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mirror := strings.Split(r.URL.Path, "/")[1]
		if got := r.Header.Get("Range"); got != "" {
			if got != "bytes=0-65535" {
				t.Errorf("unexpected Range %q", got)
			}
			mu.Lock()
			count++
			if count == 3 {
				close(all)
			}
			mu.Unlock()
			select {
			case <-all:
			case <-r.Context().Done():
				return
			}
			switch mirror {
			case "unavailable":
				http.Error(w, "denied", http.StatusForbidden)
				return
			case "slow":
				time.Sleep(100 * time.Millisecond)
				// Simulate a server ignoring Range.
				_, _ = w.Write(valid)
			default:
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(valid[:geoIPSample])
			}
			return
		}
		if strings.HasSuffix(r.URL.Path, ".sha256sum") {
			fmt.Fprintf(w, "%x  geoip.dat\n", sha256.Sum256(valid))
			return
		}
		mu.Lock()
		downloads = append(downloads, mirror)
		mu.Unlock()
		if mirror == "fast" {
			_, _ = w.Write(bytes.Repeat([]byte("x"), len(valid)))
			return
		}
		_, _ = w.Write(valid)
	}))
	defer s.Close()
	path := filepath.Join(t.TempDir(), "GeoIP.dat")
	mirrors := []string{s.URL + "/slow", s.URL + "/unavailable", s.URL + "/fast"}
	if err := downloadGeoIP(t.Context(), s.Client(), mirrors, "geoip.dat", path); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, valid) {
		t.Fatalf("invalid published database: %v, bytes=%d", err, len(got))
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(downloads, ",") != "fast,slow" {
		t.Fatalf("unexpected download order %v", downloads)
	}
}

func TestGeoIPDownloadFailureLeavesNoPartialFiles(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sha256sum") {
			fmt.Fprintf(w, "%x  country.mmdb\n", sha256.Sum256([]byte("truncated")))
			return
		}
		if r.Header.Get("Range") != "" {
			_, _ = w.Write(make([]byte, geoIPSample))
			return
		}
		_, _ = w.Write([]byte("truncated"))
	}))
	defer s.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "Country.mmdb")
	download := func(ctx context.Context) error {
		return downloadGeoIP(ctx, s.Client(), []string{s.URL}, "country.mmdb", path)
	}
	if err := download(t.Context()); err == nil {
		t.Fatal("accepted truncated database")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := download(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled download: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected files %v, err=%v", entries, err)
	}
}

func TestGeoIPRespectsCachedDatabasesAndRejectsSymlinks(t *testing.T) {
	for _, name := range []string{"country.MMDB", "geoip.metadb", "geoip.db", "geoip.dat"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if name != "geoip.dat" {
				if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("geodata-mode: false\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, []byte("already installed"), 0o644); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel() // Any attempt to use the network will fail.
			inst := platform.Installation{ConfigDir: dir}
			if err := ensureGeoIP(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".old", path); err != nil {
				t.Fatal(err)
			}
			if err := ensureGeoIP(ctx, inst); err == nil || errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected symlink result: %v", err)
			}
		})
	}
}

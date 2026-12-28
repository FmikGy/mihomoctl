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

func TestGeoDataRanksSamplesAndFallsBackOnCorruption(t *testing.T) {
	valid := bytes.Repeat([]byte("ab"), geoSampleBytes)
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
				_, _ = w.Write(valid[:geoSampleBytes])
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
	if err := downloadGeoFile(t.Context(), s.Client(), mirrors, "geoip.dat", path); err != nil {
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

func TestGeoDataDownloadFailureLeavesNoPartialFiles(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sha256sum") {
			fmt.Fprintf(w, "%x  country.mmdb\n", sha256.Sum256([]byte("truncated")))
			return
		}
		if r.Header.Get("Range") != "" {
			_, _ = w.Write(make([]byte, geoSampleBytes))
			return
		}
		_, _ = w.Write([]byte("truncated"))
	}))
	defer s.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "Country.mmdb")
	download := func(ctx context.Context) error {
		return downloadGeoFile(ctx, s.Client(), []string{s.URL}, "country.mmdb", path)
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

func TestGeoDataRespectsCachedDatabasesAndRejectsSymlinks(t *testing.T) {
	cached := []string{"country.MMDB", "geoip.dat", "geosite.dat"}
	for _, name := range cached {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			for _, file := range cached {
				if err := os.WriteFile(filepath.Join(dir, file), []byte("already installed"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel() // Any attempt to use the network will fail.
			inst := platform.Installation{ConfigDir: dir}
			if err := ensureGeoData(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".old", path); err != nil {
				t.Fatal(err)
			}
			if err := ensureGeoData(ctx, inst); err == nil || errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected symlink result: %v", err)
			}
		})
	}
}

func TestGeoDataDownloadsAllThreeAndRetriesOnlyMissingFile(t *testing.T) {
	dir := t.TempDir()
	// Other MMDB formats must not suppress the requested Country.mmdb.
	if err := os.WriteFile(filepath.Join(dir, "geoip.metadb"), []byte("legacy"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"country.mmdb": bytes.Repeat([]byte("a"), geoSampleBytes),
		"geoip.dat":    bytes.Repeat([]byte("b"), geoSampleBytes),
		"geosite.dat":  bytes.Repeat([]byte("c"), geoSampleBytes),
	}
	var mu sync.Mutex
	probes := map[string]int{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asset := strings.TrimSuffix(filepath.Base(r.URL.Path), ".sha256sum")
		data, ok := files[asset]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".sha256sum") {
			fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(data), asset)
			return
		}
		mu.Lock()
		sample := r.Header.Get("Range") != ""
		if sample {
			probes[asset]++
		}
		fail := asset == "geosite.dat" && !sample && probes[asset] == 1
		mu.Unlock()
		if fail {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	run := func() error {
		return ensureGeoFiles(t.Context(), server.Client(), []string{server.URL}, dir)
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "GeoSite.dat") {
		t.Fatalf("expected an error identifying GeoSite.dat, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "GeoSite.dat")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed file was published: %v", err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Country.mmdb", "GeoIP.dat", "GeoSite.dat"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(data, files[strings.ToLower(name)]) {
			t.Errorf("invalid %s content, err = %v", name, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if probes["country.mmdb"] != 1 || probes["geoip.dat"] != 1 || probes["geosite.dat"] != 2 {
		t.Fatalf("unexpected probe counts %v", probes)
	}
}

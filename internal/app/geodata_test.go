package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	"google.golang.org/protobuf/encoding/protowire"

	"mihomoctl/internal/platform"
)

// Build small valid custom databases for offline tests. Mirror responses also
// need enough data to serve a full speed probe.
func testGeoFiles(t *testing.T, full bool) map[string][]byte {
	t.Helper()
	tree, err := mmdbwriter.New(mmdbwriter.Options{
		IPVersion: 4, RecordSize: 24, DatabaseType: "Test", IncludeReservedNetworks: true,
		Languages: []string{"en"}, Description: map[string]string{"en": "Test"}, BuildEpoch: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, network, err := net.ParseCIDR("192.0.2.0/24")
	if err != nil {
		t.Fatal(err)
	}
	record := mmdbtype.Map{"country": mmdbtype.Map{"iso_code": mmdbtype.String("CN")}}
	if full {
		record["padding"] = mmdbtype.Bytes(make([]byte, geoSampleBytes))
	}
	if err := tree.Insert(network, record); err != nil {
		t.Fatal(err)
	}
	var mmdb bytes.Buffer
	if _, err := tree.WriteTo(&mmdb); err != nil {
		t.Fatal(err)
	}
	field := func(num protowire.Number, b []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), b)
	}
	list := func(rule []byte) []byte {
		rules := field(2, rule)
		if full {
			rules = bytes.Repeat(rules, 1+geoSampleBytes/len(rules))
		}
		return field(1, append(field(1, []byte("CN")), rules...))
	}
	return map[string][]byte{
		"country.mmdb": mmdb.Bytes(),
		"geoip.dat":    list(append(field(1, []byte{192, 0, 2, 0}), 0x10, 24)),
		"geosite.dat":  list(field(2, []byte("example.org"))),
	}
}

func writeCachedGeoData(t *testing.T, dir string) {
	t.Helper()
	for name, data := range testGeoFiles(t, false) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGeoDataRanksSamplesAndFallsBackOnCorruption(t *testing.T) {
	valid := testGeoFiles(t, true)["geoip.dat"]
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
	files := testGeoFiles(t, false)
	cached := []string{"country.MMDB", "geoip.dat", "geosite.dat"}
	for _, name := range cached {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			for _, file := range cached {
				if err := os.WriteFile(filepath.Join(dir, file), files[strings.ToLower(file)], 0o644); err != nil {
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
	files := testGeoFiles(t, true)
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

func TestGeoDataChecksWholeFilesAndRuleTypes(t *testing.T) {
	files := testGeoFiles(t, true)
	for name, data := range files {
		if !validGeoData(name, data) {
			t.Fatalf("rejected valid %s", name)
		}
		for _, broken := range [][]byte{nil, {0x0a}, data[:len(data)-1], bytes.Repeat([]byte("<html>"), geoSampleBytes)} {
			if validGeoData(name, broken) {
				t.Fatalf("accepted damaged %s (%d bytes)", name, len(broken))
			}
		}
	}
	invalidCIDR := bytes.Clone(files["geoip.dat"])
	invalidCIDR[len(invalidCIDR)-1] = 33 // An IPv4 prefix cannot be longer than 32 bits.
	if validGeoData("geoip.dat", invalidCIDR) {
		t.Fatal("accepted an invalid CIDR in the last record")
	}
	if validGeoData("geoip.dat", files["geosite.dat"]) || validGeoData("geosite.dat", files["geoip.dat"]) {
		t.Fatal("accepted swapped DAT files")
	}
}

func TestGeoDataFailedRepairPreservesOriginalAndConcurrentUpdates(t *testing.T) {
	valid := testGeoFiles(t, true)["geoip.dat"]
	for _, tc := range []string{"invalid format", "bad digest", "updated in place", "replaced"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "GeoIP.dat")
			old := []byte("broken")
			if err := os.WriteFile(path, old, 0o644); err != nil {
				t.Fatal(err)
			}
			body := valid
			if tc == "invalid format" {
				body = bytes.Repeat([]byte("x"), len(valid))
			}
			digest := sha256.Sum256(body)
			if tc == "bad digest" {
				digest[0] ^= 1
			}
			custom := testGeoFiles(t, false)["geoip.dat"]
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".sha256sum") {
					fmt.Fprintf(w, "%x  geoip.dat\n", digest)
					return
				}
				if r.Header.Get("Range") == "" {
					switch tc {
					case "updated in place":
						if err := os.WriteFile(path, custom, 0o644); err != nil {
							t.Error(err)
						}
					case "replaced":
						if err := atomicWrite(path, custom, 0o644); err != nil {
							t.Error(err)
						}
					}
				}
				_, _ = w.Write(body)
			}))
			defer server.Close()
			err := downloadGeoFile(t.Context(), server.Client(), []string{server.URL}, "geoip.dat", path)
			if err == nil {
				t.Fatal("unexpected repair success")
			}
			want := old
			if tc == "updated in place" || tc == "replaced" {
				want = custom
				if !errors.Is(err, os.ErrExist) {
					t.Fatalf("unexpected update error: %v", err)
				}
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("lost original or updated data: %v", err)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Fatalf("left temporary files: %v %v", entries, err)
			}
		})
	}
}

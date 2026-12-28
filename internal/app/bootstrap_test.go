package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"mihomoctl/internal/domain"
	"mihomoctl/internal/platform"
)

// Keep all systemd and filesystem changes inside the test fixture.
type bootstrapRunner struct {
	paths          bootstrapPaths
	reloads        int
	failValidation bool
	realCore       bool
}

func (r *bootstrapRunner) Run(ctx context.Context, name string, args ...string) (platform.CommandResult, error) {
	switch name {
	case "systemctl":
		switch args[0] {
		case "daemon-reload":
			r.reloads++
			return platform.CommandResult{}, nil
		case "show":
			if r.reloads == 0 {
				return platform.CommandResult{Stdout: []byte("LoadState=not-found\n")}, nil
			}
			output := fmt.Sprintf("LoadState=loaded\nFragmentPath=%s\nExecStart={ path=%s ; argv[]=%s -d %s ; ignore_errors=no ; }\nActiveState=inactive\n",
				r.paths.unit, r.paths.binary, r.paths.binary, r.paths.home)
			return platform.CommandResult{Stdout: []byte(output)}, nil
		}
	case r.paths.binary:
		if r.failValidation {
			return platform.CommandResult{}, errors.New("rejected test config")
		}
		if r.realCore {
			return (platform.ExecRunner{}).Run(ctx, name, args...)
		}
		return platform.CommandResult{}, nil
	}
	return platform.CommandResult{}, fmt.Errorf("unexpected command %s %v", name, args)
}

func newBootstrapFixture(t *testing.T) (*App, *bootstrapRunner) {
	t.Helper()
	root := t.TempDir()
	paths := bootstrapPaths{
		bundle: filepath.Join(root, "bundle"),
		binary: filepath.Join(root, "bin", "mihomo"),
		unit:   filepath.Join(root, "systemd", "mihomo.service"),
		home:   filepath.Join(root, "mihomo"),
	}
	for _, dir := range []string{paths.bundle, paths.home} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runner := &bootstrapRunner{paths: paths}
	a, err := New(WithPaths(testPaths(root)), WithRunner(runner), WithEUID(func() int { return 0 }))
	if err != nil {
		t.Fatal(err)
	}
	a.bootstrap = paths
	return a, runner
}

func initWithoutHostCore(t *testing.T, a *App) error {
	t.Helper()
	d := platform.NewDiscoverer(a.runner)
	d.BinaryNames = nil
	d.BinaryPaths = []string{a.bootstrap.binary}
	return a.withMutation(t.Context(), func() error {
		return a.initializeRoot(t.Context(), domain.InitOptions{}, d)
	})
}

func writeTestBundle(t *testing.T, paths bootstrapPaths) {
	t.Helper()
	var gz bytes.Buffer
	writer := gzip.NewWriter(&gz)
	if _, err := writer.Write([]byte("fake core")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"arch":"%s","sha256":"%x"}`, runtime.GOARCH, sha256.Sum256(gz.Bytes()))
	if err := os.WriteFile(filepath.Join(paths.bundle, "mihomo.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.bundle, "mihomo.gz"), gz.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Country.mmdb", "geoip.dat", "GeoSite.dat"} {
		if err := os.WriteFile(filepath.Join(paths.home, name), []byte("cached"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBootstrapCreatesInactiveServiceAndValidatesInitialConfig(t *testing.T) {
	a, runner := newBootstrapFixture(t)
	p := a.bootstrap
	writeTestBundle(t, p)
	if err := initWithoutHostCore(t, a); err != nil {
		t.Fatal(err)
	}
	if runner.reloads != 1 || a.state == nil || a.state.Installation.BinaryPath != p.binary {
		t.Fatalf("reloads = %d, initialized = %t", runner.reloads, a.state != nil)
	}
	for path, marker := range map[string]string{
		p.binary:                             "fake core",
		p.unit:                               "ExecStart=" + p.binary + " -d " + p.home,
		filepath.Join(p.home, "config.yaml"): "external-controller: 127.0.0.1:9090",
		filepath.Join(p.home, "geoip.dat"):   "cached",
	} {
		content, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(content), marker) {
			t.Errorf("%s missing %q: %v", path, marker, err)
		}
	}
	if info, err := os.Stat(p.binary); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("bad executable permissions: %v %v", info, err)
	}
	if err := a.Initialize(t.Context(), domain.InitOptions{}); err == nil || runner.reloads != 1 {
		t.Fatal("repeated init should not reinstall")
	}
}

func TestBootstrapRejectsBadDigestAndRollsBackNewFiles(t *testing.T) {
	for _, failure := range []string{"digest", "unit exists", "validation"} {
		t.Run(failure, func(t *testing.T) {
			a, runner := newBootstrapFixture(t)
			p := a.bootstrap
			writeTestBundle(t, p)
			switch failure {
			case "digest":
				if err := os.WriteFile(filepath.Join(p.bundle, "mihomo.gz"), []byte("broken"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "unit exists":
				if err := os.MkdirAll(filepath.Dir(p.unit), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/dev/null", p.unit); err != nil {
					t.Fatal(err)
				}
			case "validation":
				runner.failValidation = true
			}
			if err := initWithoutHostCore(t, a); err == nil {
				t.Fatal("expected init failure")
			}
			for _, path := range []string{p.binary, p.unit, a.paths.ConfigFile, filepath.Join(p.home, "config.yaml")} {
				if path == p.unit && failure == "unit exists" {
					if dest, err := os.Readlink(path); err != nil || dest != "/dev/null" {
						t.Fatal("existing unit replaced")
					}
				} else if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected file after rollback: %s (%v)", path, err)
				}
			}
			if failure == "validation" && runner.reloads != 2 {
				t.Fatal("did not reload systemd after rollback")
			}
		})
	}
}

func TestBootstrapHonorsExplicitService(t *testing.T) {
	a, runner := newBootstrapFixture(t)
	writeTestBundle(t, a.bootstrap)
	err := a.Initialize(t.Context(), domain.InitOptions{Service: "custom.service"})
	if !errors.Is(err, platform.ErrUnitNotFound) || runner.reloads != 0 {
		t.Fatalf("override triggered installation: reloads = %d, err = %v", runner.reloads, err)
	}
}

func TestBootstrapReusesInstalledCoreAndKeepsExistingConfig(t *testing.T) {
	a, _ := newBootstrapFixture(t)
	p := a.bootstrap
	if err := os.MkdirAll(filepath.Dir(p.binary), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{
		p.binary:                              "existing core",
		filepath.Join(p.home, "config.yaml"):  "mode: direct\nmixed-port: 8901\n",
		filepath.Join(p.home, "Country.mmdb"): "installed",
		filepath.Join(p.home, "GeoIP.dat"):    "installed",
		filepath.Join(p.home, "GeoSite.dat"):  "installed",
	} {
		if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := initWithoutHostCore(t, a); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(p.binary); err != nil || string(data) != "existing core" {
		t.Fatal("pre-existing core changed")
	}
	if a.state.Settings.MixedPort == nil || *a.state.Settings.MixedPort != 8901 || a.state.Settings.Mode != domain.ModeDirect {
		t.Fatal("pre-existing configuration was ignored")
	}
}

// Run after make bundle. Use real mirrors and the verified native binary but
// leave systemd and all installation paths isolated.
func TestBundledMihomoIntegration(t *testing.T) {
	if os.Getenv("MIHOMO_BUNDLE_INTEGRATION") != "1" {
		t.Skip("set MIHOMO_BUNDLE_INTEGRATION=1 after make bundle")
	}
	a, runner := newBootstrapFixture(t)
	bundle, err := filepath.Abs(filepath.Join("..", "..", "packaging", "bundle", runtime.GOARCH))
	if err != nil {
		t.Fatal(err)
	}
	a.bootstrap.bundle = bundle
	runner.realCore = true
	if err := a.FetchGeoIP(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Country.mmdb", "GeoIP.dat", "GeoSite.dat"} {
		info, err := os.Stat(filepath.Join(a.bootstrap.home, name))
		if err != nil || info.Size() < geoSampleBytes {
			t.Fatalf("missing or truncated %s: %v", name, err)
		}
		t.Logf("%s: %d bytes", name, info.Size())
	}
	if err := initWithoutHostCore(t, a); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(a.bootstrap.home, "validate.yaml")
	// Disable remote fallback to verify that the downloaded files work locally.
	for _, mode := range []bool{true, false} {
		raw := fmt.Sprintf(`geodata-mode: %t
geox-url:
  mmdb: http://127.0.0.1:1/country.mmdb
  geoip: http://127.0.0.1:1/geoip.dat
  geosite: http://127.0.0.1:1/geosite.dat
rules:
  - GEOSITE,CN,DIRECT
  - GEOIP,CN,DIRECT
  - MATCH,DIRECT
`, mode)
		if err := os.WriteFile(config, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		result, err := runner.Run(t.Context(), a.bootstrap.binary, "-t", "-d", a.bootstrap.home, "-f", config)
		if err != nil {
			t.Fatalf("mihomo -t (geodata-mode=%t): %v\n%s\n%s", mode, err, result.Stdout, result.Stderr)
		}
		t.Logf("geodata-mode=%t: %s", mode, result.Stdout)
	}
}

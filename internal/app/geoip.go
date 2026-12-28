package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"mihomoctl/internal/i18n"
	"mihomoctl/internal/platform"
)

const (
	geoIPSample = 64 << 10
	geoIPLimit  = 64 << 20
)

// FetchGeoIP is also used by package scripts before any controller state exists.
func (a *App) FetchGeoIP(ctx context.Context) error {
	if !a.isRoot() {
		return a.runElevated(ctx, []string{"config", "fetch-geoip", "--output", "json"}, "")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return a.withMutation(ctx, func() error {
		a.mu.RLock()
		state, loadErr := a.state, a.stateLoadErr
		a.mu.RUnlock()
		if loadErr != nil {
			return loadErr
		}
		if state != nil {
			return ensureGeoIP(ctx, state.Installation)
		}
		installation, _ := platform.NewDiscoverer(a.runner).Discover(ctx)
		if installation.ConfigDir == "" && installation.ConfigPath == "" {
			installation.ConfigDir = a.bootstrap.home
		}
		return ensureGeoIP(ctx, installation)
	})
}

func ensureGeoIP(ctx context.Context, installation platform.Installation) error {
	dir, config := installation.ConfigDir, installation.ConfigPath
	if dir == "" && config != "" {
		dir = filepath.Dir(config)
	}
	if config == "" {
		config = filepath.Join(dir, "config.yaml")
	}
	if os.Geteuid() == 0 {
		if err := platform.EnsureRootManagedDirectory(dir); err != nil {
			return err
		}
	}
	// Match Mihomo's case-insensitive lookup, including older MMDB names.
	asset, filename := "geoip.dat", "GeoIP.dat"
	raw, err := platform.ReadManagedConfig(config, platform.MaxManagedConfigBytes)
	if err == nil {
		var settings struct {
			GeodataMode bool `yaml:"geodata-mode"`
		}
		if err := yaml.Unmarshal(raw, &settings); err != nil {
			return i18n.Errorf("无法读取 Mihomo 配置中的 geodata-mode")
		}
		if !settings.GeodataMode {
			asset, filename = "country.mmdb", "Country.mmdb"
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		name := strings.ToLower(entry.Name())
		if name == asset || (asset == "country.mmdb" && (name == "geoip.db" || name == "geoip.metadb")) {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() == 0 {
				return i18n.Errorf("已有 GeoIP 数据库不是非空普通文件: %s", entry.Name())
			}
			return nil
		}
	}
	mirrors := []string{
		"https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest",
		"https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/release",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release",
		"https://fastly.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release",
	}
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	return downloadGeoIP(ctx, client, mirrors, asset, filepath.Join(dir, filename))
}

func downloadGeoIP(ctx context.Context, client *http.Client, mirrors []string, asset, path string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	type probe struct {
		url     string
		elapsed time.Duration
		err     error
	}
	results := make(chan probe, len(mirrors))
	for _, mirror := range mirrors {
		go func() {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			url := mirror + "/" + asset
			start := time.Now()
			err := readGeoIP(ctx, client, url, true, func(r io.Reader) error {
				_, err := io.CopyN(io.Discard, r, geoIPSample)
				return err
			})
			results <- probe{url, time.Since(start), err}
		}()
	}
	var ranked []probe
	for range mirrors {
		if result := <-results; result.err == nil {
			ranked = append(ranked, result)
		}
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].elapsed < ranked[j].elapsed })
	var failures []error
	for _, result := range ranked {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempt, stop := context.WithTimeout(ctx, 25*time.Second)
		err := fetchGeoIPFile(attempt, client, result.url, asset, path)
		stop()
		if err == nil {
			return nil
		}
		if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrPermission) {
			return err
		}
		failures = append(failures, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(failures) == 0 {
		return i18n.Errorf("GeoIP 镜像测速全部失败")
	}
	return i18n.Errorf("GeoIP 镜像下载或校验失败: %w", errors.Join(failures...))
}

func fetchGeoIPFile(ctx context.Context, client *http.Client, url, asset, path string) error {
	var expected string
	err := readGeoIP(ctx, client, url+".sha256sum", false, func(r io.Reader) error {
		raw, err := io.ReadAll(io.LimitReader(r, 513))
		if err != nil {
			return err
		}
		fields := strings.Fields(string(raw))
		if len(raw) > 512 || len(fields) != 2 || len(fields[0]) != 64 || fields[1] != asset {
			return errors.New("invalid GeoIP checksum file")
		}
		expected = fields[0]
		return nil
	})
	if err != nil {
		return err
	}
	return readGeoIP(ctx, client, url, false, func(r io.Reader) error {
		return createManagedFile(path, 0o644, nil, func(w io.Writer) error {
			hash := sha256.New()
			n, err := io.Copy(io.MultiWriter(w, hash), io.LimitReader(r, geoIPLimit+1))
			if err != nil {
				return err
			}
			if n < geoIPSample || n > geoIPLimit || !strings.EqualFold(fmt.Sprintf("%x", hash.Sum(nil)), expected) {
				return errors.New("invalid GeoIP size or SHA-256")
			}
			return nil
		})
	})
}

func readGeoIP(ctx context.Context, client *http.Client, url string, sample bool, read func(io.Reader) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if sample {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", geoIPSample-1))
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Some mirrors ignore Range. Read only the sample even on a full 200.
	if resp.StatusCode != http.StatusOK && !(sample && resp.StatusCode == http.StatusPartialContent) {
		return fmt.Errorf("%s: HTTP %d", req.URL.Hostname(), resp.StatusCode)
	}
	return read(resp.Body)
}

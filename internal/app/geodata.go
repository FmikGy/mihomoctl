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
	"sync"
	"time"

	"mihomoctl/internal/i18n"
	"mihomoctl/internal/platform"
)

const (
	geoSampleBytes = 64 << 10
	geoFileLimit   = 64 << 20
)

// FetchGeoIP prepares both GeoIP formats and GeoSite, even before init.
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
			return a.ensureGeoData(ctx, state.Installation)
		}
		installation, _ := platform.NewDiscoverer(a.runner).Discover(ctx)
		if installation.ConfigDir == "" && installation.ConfigPath == "" {
			installation.ConfigDir = a.bootstrap.home
		}
		return a.ensureGeoData(ctx, installation)
	})
}

func ensureGeoData(ctx context.Context, installation platform.Installation) error {
	dir := installation.ConfigDir
	if dir == "" && installation.ConfigPath != "" {
		dir = filepath.Dir(installation.ConfigPath)
	}
	if os.Geteuid() == 0 {
		if err := platform.EnsureRootManagedDirectory(dir); err != nil {
			return err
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
	return ensureGeoFiles(ctx, client, mirrors, dir)
}

// Profiles can change geodata-mode. Prepare both formats and GeoSite without
// reading or modifying the active configuration. Each file gets its own
// mirror ranking so one failed download doesn't cancel the others.
func ensureGeoFiles(ctx context.Context, client *http.Client, mirrors []string, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	names := [...]string{"Country.mmdb", "GeoIP.dat", "GeoSite.dat"}
	var failures [len(names)]error
	var downloads sync.WaitGroup
	for i, name := range names {
		// Match Mihomo's case-insensitive lookup. Repair that same path so
		// the core cannot keep loading a broken lower-case copy.
		path := filepath.Join(dir, name)
		for _, entry := range entries {
			if !strings.EqualFold(entry.Name(), name) {
				continue
			}
			if !entry.Type().IsRegular() {
				failures[i] = i18n.Errorf("%s: %w", name, i18n.Errorf("已有数据库必须是普通文件"))
			}
			path = filepath.Join(dir, entry.Name())
			break
		}
		if failures[i] != nil {
			continue
		}
		downloads.Go(func() {
			if err := downloadGeoFile(ctx, client, mirrors, strings.ToLower(name), path); err != nil {
				failures[i] = i18n.Errorf("%s: %w", name, err)
			}
		})
	}
	downloads.Wait()
	return errors.Join(failures[:]...)
}

func downloadGeoFile(ctx context.Context, client *http.Client, mirrors []string, asset, path string) error {
	data, existing, err := readRegularFileNoFollow(path, geoFileLimit)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && validGeoData(asset, data) {
		return nil
	}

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
			err := readGeoFile(ctx, client, url, true, func(r io.Reader) error {
				_, err := io.CopyN(io.Discard, r, geoSampleBytes)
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
		err := fetchGeoFile(attempt, client, result.url, asset, path, existing)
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
		return i18n.Errorf("镜像测速全部失败")
	}
	return i18n.Errorf("镜像下载或校验失败: %w", errors.Join(failures...))
}

func fetchGeoFile(ctx context.Context, client *http.Client, url, asset, path string, existing os.FileInfo) error {
	var expected string
	err := readGeoFile(ctx, client, url+".sha256sum", false, func(r io.Reader) error {
		raw, err := io.ReadAll(io.LimitReader(r, 513))
		if err != nil {
			return err
		}
		fields := strings.Fields(string(raw))
		if len(raw) > 512 || len(fields) != 2 || len(fields[0]) != 64 || fields[1] != asset {
			return errors.New("invalid geodata checksum file")
		}
		expected = fields[0]
		return nil
	})
	if err != nil {
		return err
	}
	return readGeoFile(ctx, client, url, false, func(r io.Reader) error {
		write := func(w io.Writer) error {
			n, err := io.Copy(w, io.LimitReader(r, geoFileLimit+1))
			if err != nil {
				return err
			}
			if n < geoSampleBytes || n > geoFileLimit {
				return errors.New("invalid geodata size")
			}
			return nil
		}
		return stageManagedFile(path, 0o644, write, func(staged string, info os.FileInfo) error {
			data, _, err := readRegularFileNoFollow(staged, geoFileLimit)
			if err != nil {
				return err
			}
			if !strings.EqualFold(fmt.Sprintf("%x", sha256.Sum256(data)), expected) || !validGeoData(asset, data) {
				return errors.New("invalid geodata format or SHA-256")
			}
			if existing == nil {
				return linkManagedFile(staged, path, info, nil)
			}
			return replaceInvalidGeoFile(staged, path, existing)
		})
	})
}

// Another updater may have repaired the file during the network requests.
// Only replace the unchanged regular file that failed our local validation.
func replaceInvalidGeoFile(staged, path string, existing os.FileInfo) error {
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(existing, current) || current.Size() != existing.Size() || !current.ModTime().Equal(existing.ModTime()) {
		return fmt.Errorf("geodata changed during download: %w", os.ErrExist)
	}
	if err := os.Rename(staged, path); err != nil {
		return err
	}
	return syncParentDirectory(path)
}

func readGeoFile(ctx context.Context, client *http.Client, url string, sample bool, read func(io.Reader) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if sample {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", geoSampleBytes-1))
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

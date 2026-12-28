package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"mihomoctl/internal/domain"
	"mihomoctl/internal/i18n"
	"mihomoctl/internal/platform"
)

// Keep the first configuration usable offline, even without a subscription.
const initialConfig = `mixed-port: 7890
allow-lan: false
mode: rule
log-level: info
geodata-mode: true
rules:
  - MATCH,DIRECT
`

const initialUnit = `[Unit]
Description=Mihomo
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=%s -d %s
Restart=on-failure
RestartSec=5
UMask=0077
NoNewPrivileges=true
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
`

// Never accept these destinations or unit arguments from the sudo caller.
type bootstrapPaths struct {
	bundle, binary, unit, home string
}

func defaultBootstrapPaths() bootstrapPaths {
	return bootstrapPaths{
		bundle: "/usr/lib/mihomoctl",
		binary: "/usr/local/bin/mihomo",
		unit:   "/etc/systemd/system/mihomo.service",
		home:   "/etc/mihomo",
	}
}

func (a *App) bootstrapInstallation(ctx context.Context, options domain.InitOptions, discoverer *platform.Discoverer, binary string) error {
	paths := a.bootstrap
	var rollback rollbackStack
	if binary == "" {
		binary = paths.binary
		if err := installBundledCore(paths, &rollback); err != nil {
			return &UnavailableError{Message: "安装随包 Mihomo 内核失败", Cause: err}
		}
	} else if binary != paths.binary && binary != "/usr/bin/mihomo" {
		return i18n.Errorf("无法为非标准路径 %s 自动创建服务，请先配置 mihomo.service", binary)
	}
	if os.Geteuid() == 0 {
		if err := platform.ValidateRootManagedExecutable(binary); err != nil {
			return rollback.fail(ctx, err)
		}
	}
	// Reload after removing the unit on rollback, including a failed first reload.
	reload := func(ctx context.Context) error {
		_, err := a.runner.Run(ctx, "systemctl", "daemon-reload")
		return err
	}
	rollback.add("systemd", reload)
	err := createManagedFile(paths.unit, 0o644, &rollback, func(w io.Writer) error {
		_, err := fmt.Fprintf(w, initialUnit, binary, paths.home)
		return err
	})
	if err != nil {
		return rollback.fail(ctx, i18n.Errorf("创建 Mihomo 服务失败: %w", err))
	}
	if err := reload(ctx); err != nil {
		return rollback.fail(ctx, err)
	}
	installation, err := discoverer.Discover(ctx)
	if err != nil {
		return rollback.fail(ctx, &UnavailableError{Message: "检测 Mihomo 安装失败", Cause: err})
	}
	if installation.UnitPath != paths.unit || installation.BinaryPath != binary ||
		installation.ConfigDir != paths.home || installation.ConfigPath != filepath.Join(paths.home, "config.yaml") {
		return rollback.fail(ctx, i18n.Errorf("新建的 Mihomo 服务与 systemd 加载的配置不一致"))
	}

	err = a.initializeInstallation(ctx, options, nil, installation, true)
	// An offline warning is returned after the service and state are committed.
	if _, warning := err.(*OperationWarning); err != nil && !warning {
		return rollback.fail(ctx, err)
	}
	return err
}

func installBundledCore(paths bootstrapPaths, rollback *rollbackStack) error {
	meta, err := platform.ReadManagedConfig(filepath.Join(paths.bundle, "mihomo.json"), 4096)
	if err != nil {
		return err
	}
	var manifest struct {
		Arch   string `json:"arch"`
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(meta, &manifest); err != nil {
		return err
	}
	compressed, err := platform.ReadManagedConfig(filepath.Join(paths.bundle, "mihomo.gz"), 64<<20)
	if err != nil {
		return err
	}
	if manifest.Arch != runtime.GOARCH || manifest.SHA256 != fmt.Sprintf("%x", sha256.Sum256(compressed)) {
		return i18n.Errorf("随包 Mihomo 内核的架构或 SHA-256 校验失败")
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return err
	}
	defer reader.Close()
	return createManagedFile(paths.binary, 0o755, rollback, func(w io.Writer) error {
		const maxBytes = 192 << 20
		n, err := io.Copy(w, io.LimitReader(reader, maxBytes+1))
		if err != nil {
			return err
		}
		if n == 0 || n > maxBytes {
			return i18n.Errorf("随包 Mihomo 内核大小无效")
		}
		return nil
	})
}

// Keep the temporary file on the target filesystem until publication. The
// caller decides whether this is a new file or a repair of a known bad file.
func stageManagedFile(path string, mode os.FileMode, write func(io.Writer) error, publish func(string, os.FileInfo) error) error {
	dir := filepath.Dir(path)
	if os.Geteuid() == 0 {
		if err := platform.EnsureRootManagedDirectory(dir); err != nil {
			return err
		}
	} else if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".mihomoctl-install-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer func() {
		if temp != nil {
			_ = temp.Close()
		}
	}()
	if err := write(temp); err != nil {
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	info, err := temp.Stat()
	if err != nil {
		return err
	}
	staged := temp.Name()
	if err := temp.Close(); err != nil {
		return err
	}
	temp = nil
	return publish(staged, info)
}

// Never replace an existing core or unit. Roll back only the inode we created.
func createManagedFile(path string, mode os.FileMode, rollback *rollbackStack, write func(io.Writer) error) error {
	return stageManagedFile(path, mode, write, func(staged string, info os.FileInfo) error {
		return linkManagedFile(staged, path, info, rollback)
	})
}

func linkManagedFile(staged, path string, info os.FileInfo, rollback *rollbackStack) error {
	if err := os.Link(staged, path); err != nil {
		return err
	}
	remove := func(context.Context) error {
		current, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !os.SameFile(info, current) {
			return fmt.Errorf("refusing to remove replaced file %s", path)
		}
		return os.Remove(path)
	}
	if err := syncParentDirectory(path); err != nil {
		return errors.Join(err, remove(context.Background()))
	}
	if rollback != nil {
		rollback.add(path, remove)
	}
	return nil
}

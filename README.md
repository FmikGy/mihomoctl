# mihomoctl

面向 Linux 的简洁 Mihomo 控制前端，提供中英文终端界面（TUI）和命令行（CLI）。

## 功能

- 查看实时流量图表、连接和日志。
- 添加、更新和切换订阅或本地配置。
- 切换策略组和节点，测试节点延迟。
- 管理 Mihomo 服务、运行模式、TUN 和监听网络设置。

## 安装

使用 systemd 的 Linux 可以直接安装发布包。GitHub Actions 在发布时获取 [Mihomo 最新稳定版](https://github.com/MetaCubeX/mihomo/releases/latest)，将对应架构的内核放进 deb、rpm 和 tar.gz。目标机无需另行下载内核。

从 [mihomoctl Releases](https://github.com/FmikGy/mihomoctl/releases/latest) 下载对应系统和架构的安装包：x86_64 选择 `amd64`，aarch64 选择 `arm64`。

在下载目录执行对应命令；通配符应只匹配本次要安装的一个文件：

```bash
# Debian / Ubuntu
sudo apt install ./mihomoctl_*.deb

# Fedora / RHEL
sudo dnf install ./mihomoctl_*.rpm
```

安装和初始化时都会检查目标机上的 `Country.mmdb`、`GeoIP.dat` 和 `GeoSite.dat`。每个缺失或损坏的文件都会单独对四个镜像测速，优先从最快的可用镜像下载。新文件通过 SHA-256 和格式校验后才会替换旧文件。下载失败不影响软件包安装，联网后可运行 `mihomoctl config fetch-geoip` 重试。tar.gz 安装和源码构建见[详细使用指南](GUIDE.md#安装)。

## 快速开始

新机器上以普通用户执行以下命令。第二步会立即启动服务并设置开机启动，可按需跳过。

```bash
mihomoctl init
mihomoctl service enable --now
mihomoctl
```

首次 `init` 在没有 `mihomo.service` 时安装随包内核并创建服务。默认配置只在本机提供直连，请在“配置”页添加并启用订阅。已有服务会沿用原内核和服务文件，接管配置前会先备份。运行中的服务会重启并接受检查，失败自动回滚。管理操作会按需调用 `sudo`。

`Tab` 切换页面，`?` 查看帮助，`q` 退出。

默认使用简体中文。可在 TUI 的“设置 → 语言”中切换，或执行 `mihomoctl language en` 持久切换为英文；`--lang en` 仅覆盖当前一次运行。

## 详细文档

[完整使用指南](GUIDE.md)包含安装、订阅、节点、设置、权限、备份恢复和开发说明。

- [配置订阅](GUIDE.md#配置与订阅) · [选择节点](GUIDE.md#节点选择与测速) · [网络设置](GUIDE.md#模式与网络设置)
- [全部快捷键](GUIDE.md#tui-快捷键) · [升级与卸载](GUIDE.md#升级与卸载) · [源码构建](GUIDE.md#源码构建与开发)

## 许可证

mihomoctl 使用 [MIT](LICENSE) 许可证。随包分发的独立 Mihomo 内核使用 [GPLv3](https://github.com/MetaCubeX/mihomo/blob/Meta/LICENSE) 许可证，版本与源码链接见随包的 `mihomo.json`。

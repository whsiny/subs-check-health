<h1 align="center">🚀 订阅检测转换工具</h1>

<p align="center">
	<a href="https://github.com/beck-8/subs-check/releases"><img src="https://img.shields.io/github/v/release/beck-8/subs-check?style=flat-square&include_prereleases&label=version" /></a>
	<a href="https://github.com/beck-8/subs-check/releases"><img src="https://img.shields.io/github/downloads/beck-8/subs-check/total.svg?style=flat-square" /></a>
  <a href="https://hub.docker.com/r/beck8/subs-check/tags"><img src="https://img.shields.io/docker/pulls/beck8/subs-check" /></a>
	<a href="https://github.com/beck-8/subs-check/issues"><img src="https://img.shields.io/github/issues-raw/beck-8/subs-check.svg?style=flat-square&label=issues" /></a>
	<a href="https://github.com/beck-8/subs-check/graphs/contributors"><img src="https://img.shields.io/github/contributors/beck-8/subs-check?style=flat-square" /></a>
	<a href="https://github.com/beck-8/subs-check/blob/master/LICENSE"><img src="https://img.shields.io/github/license/beck-8/subs-check?style=flat-square" /></a>
</p>

---

> **本仓库是 [`beck-8/subs-check`](https://github.com/beck-8/subs-check) v1.6.6 的修改版（fork），不是上游官方仓库。**
>
> - 当前修改版：<https://github.com/whsiny/subs-check-health>
> - 上游项目：<https://github.com/beck-8/subs-check>
> - 当前镜像：`ghcr.io/whsiny/subs-check-health:latest`（公开镜像，`linux/amd64`）
> - 许可证：GPL-3.0（保留上游 `LICENSE`；第三方来源与修改说明见 [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md)）
>
> **当前修改版特点**
> - 新增独立**健康度模块**：SQLite 节点池、定期 URLTest 采样、Bettbox 健康度评分/Cost、保护期、冷却期和删除策略
> - 新增健康度 Web 页面 `/admin/health`，以及 `/api/health/nodes`、`/api/health/overview` 只读接口
> - 健康度运行参数可通过 `health` 配置调整：采样间隔、并发、单轮预算、探测超时、保护期、冷却期、历史保留等
> - 默认每 10 分钟采样一轮；保护期默认 3 天、冷却期默认 7 天、历史保留默认 7 天
> - 支持清空健康度历史并重置保护期：`POST /api/health/clear-history`
> - 精简健康度日志；本轮无候选节点时跳过空的正式检测流水线
> - 使用 GitHub Actions 自动构建并推送 GHCR 镜像

> **✨ 修复逻辑、简化操作、增加功能、节省内存、一键启动无需配置**

> **⚠️ 注意：** 功能更新频繁，请查看最新的[配置文件](https://github.com/beck-8/subs-check/blob/master/config/config.example.yaml)以获取最新功能。  
> **⚠️ 注意：** 如果想要查看功能更新，可以参照 [示例配置提交历史](https://github.com/beck-8/subs-check/commits/master/config/config.example.yaml),这里有变动说明有更功能/逻辑更新

## 📸 预览


![preview](./doc/images/preview.png)  
![result](./doc/images/results.png)  
![admin](./doc/images/admin.png)
| | |
|---|---|
| ![tgram](./doc/images/tgram.png) | ![dingtalk](./doc/images/dingtalk.png)  |

## ✨ 功能特性

- **🔗 订阅合并**
- **🔍 节点可用性检测**
- **🗑️ 节点去重**
- **⏱️ 节点测速**
- **🎬 流媒体平台解锁检测**
- **✏️ 节点重命名**
- **🔄 任意格式订阅转换**
- **🔔 支持100+通知渠道**
- **🌐 内置 Sub-Store**
- **🖥️ WEB 控制面板**
- **⏰ 支持 Crontab 表达式**
- **🖥️ 多平台支持**

## 🩺 健康度模块（本修改版新增）

在 `config.yaml` 中启用：

```yaml
health:
  enabled: true
  filter_mode: both
  min_score: 60
  max_latency: 300
  max_cost: 400
  min_tests: 21

  # 运行参数（省略时使用默认值）
  sample_interval_minutes: 10
  round_budget_seconds: 240
  sample_concurrency: 32
  probe_timeout_ms: 5000
  test_url: "http://www.google.com/blank.html"
  protection_days: 3
  cooldown_days: 7
  history_days: 7
  raw_retention_hours: 24
```

健康度模块会在正式检测前独立采样节点，并将评分、历史样本、保护期和冷却状态保存在 SQLite 数据库中。它不会改变 Bettbox 评分公式、Cost 计算方式和健康度筛选阈值。

启用后可以在 Web 控制台访问：

- `/admin/health`：节点池情况、Cost 分布、节点明细
- `/api/health/nodes`：节点健康度只读 API（含完整字段）
- `/api/health/overview`：健康度页面 API（服务端隐藏节点地址）
- `POST /api/health/clear-history`：清空历史样本并重置保护期（需要 `X-API-Key`）

健康度日志默认只保留启动、迁移、异常和实际删除/清空等生命周期事件，常规节点池和 Cost 分布信息请在 Web UI 或 `health-nodes.txt` 查看。完整配置说明见 [config/config.example.yaml](./config/config.example.yaml)。

## 🛠️ 部署与使用 
> 首次运行会在当前目录生成默认配置文件。

### 🚀 一键安装（Linux）

> 注意：一键安装脚本来自上游项目，会下载上游发行版；如需使用本修改版的健康度功能，请使用 Docker 镜像或源码构建。

```bash
# 默认安装
bash <(curl -fsSL https://raw.githubusercontent.com/beck-8/subs-check/master/install.sh)

# 使用 wget
bash <(wget -qO- https://raw.githubusercontent.com/beck-8/subs-check/master/install.sh)

# 如果无法访问 GitHub，可使用代理
bash <(curl -fsSL https://ghfast.top/https://raw.githubusercontent.com/beck-8/subs-check/master/install.sh) https://ghfast.top/

# Alpine 等无 bash 环境
wget -qO /tmp/install.sh https://raw.githubusercontent.com/beck-8/subs-check/master/install.sh && sh /tmp/install.sh && rm -f /tmp/install.sh
```

<details>
  <summary>脚本说明</summary>

安装脚本会自动执行以下操作：
1. 检测系统架构（x86_64 / aarch64）
2. 从 GitHub Releases 下载最新版本
3. 安装到 `/opt/subs-check` 目录
4. 配置 systemd 服务
5. 交互式选择是否开机自启动
6. 交互式选择是否立即启动

**服务管理：**
```bash
systemctl start subs-check    # 启动
systemctl stop subs-check     # 停止
systemctl restart subs-check  # 重启
systemctl status subs-check   # 状态
journalctl -u subs-check -f   # 日志
```

**卸载方法：**
```bash
systemctl stop subs-check
systemctl disable subs-check
rm -rf /opt/subs-check /etc/systemd/system/subs-check.service
systemctl daemon-reload
```

</details>

### 🪜 代理设置（可选）
<details>
  <summary>展开查看</summary>

如果拉取非Github订阅速度慢，可使用通用的 HTTP_PROXY HTTPS_PROXY 环境变量加快速度；此变量不会影响节点测试速度
```bash
# HTTP 代理示例
export HTTP_PROXY=http://username:password@192.168.1.1:7890
export HTTPS_PROXY=http://username:password@192.168.1.1:7890

# SOCKS5 代理示例
export HTTP_PROXY=socks5://username:password@192.168.1.1:7890
export HTTPS_PROXY=socks5://username:password@192.168.1.1:7890

# SOCKS5H 代理示例
export HTTP_PROXY=socks5h://username:password@192.168.1.1:7890
export HTTPS_PROXY=socks5h://username:password@192.168.1.1:7890
```
如果想加速github的链接，可使用网上公开的github proxy，或者使用下方自建测速地址处的worker.js自建加速
```
# Github Proxy，获取订阅使用，结尾要带的 /
# github-proxy: "https://ghfast.top/"
github-proxy: "https://custom-domain/raw/"
```

</details>

### 🌐 自建测速地址（可选）
<details>
  <summary>展开查看</summary>

> **⚠️ 注意：** 避免使用 Speedtest 或 Cloudflare 下载链接，因为部分节点会屏蔽测速网站。

1. 将 [worker.js](./doc/cloudflare/worker.js) 部署到 Cloudflare Workers。
2. 绑定自定义域名（避免被节点屏蔽）。
3. 在配置文件中设置 `speed-test-url` 为你的 Workers 地址：

```yaml
# 100MB
speed-test-url: https://custom-domain/speedtest?bytes=104857600
# 1GB
speed-test-url: https://custom-domain/speedtest?bytes=1073741824
```

</details>

### 🐳 Docker 运行

> 镜像由本仓库 GitHub Actions 自动构建并推送到 `ghcr.io/whsiny/subs-check-health`，公开镜像可直接拉取，无需登录。
>
> **⚠️ 注意：**  
> - 限制内存请使用 `--memory="500m"`。  
> - 可通过环境变量 `API_KEY` 设置 Web 控制面板的 API Key。

```bash
# 基础运行
docker run -d \
  --name subs-check \
  -p 8299:8299 \
  -p 8199:8199 \
  -v ./config:/app/config \
  -v ./output:/app/output \
  --restart always \
  ghcr.io/whsiny/subs-check-health:latest

# 使用代理运行
docker run -d \
  --name subs-check \
  -p 8299:8299 \
  -p 8199:8199 \
  -e HTTP_PROXY=http://192.168.1.1:7890 \
  -e HTTPS_PROXY=http://192.168.1.1:7890 \
  -v ./config:/app/config \
  -v ./output:/app/output \
  --restart always \
  ghcr.io/whsiny/subs-check-health:latest
```

### 📜 Docker-Compose

```yaml
version: "3"
services:
  subs-check:
    image: ghcr.io/whsiny/subs-check-health:latest
    container_name: subs-check
    volumes:
      - ./config:/app/config
      - ./output:/app/output
    ports:
      - "8299:8299"
      - "8199:8199"
    environment:
      - TZ=Asia/Shanghai
      # - HTTP_PROXY=http://192.168.1.1:7890
      # - HTTPS_PROXY=http://192.168.1.1:7890
      # - API_KEY=subs-check
    restart: always
    network_mode: bridge
```
### 📦 二进制文件运行

当前修改版推荐使用上面的 GHCR 镜像，或从本仓库源码构建；上游项目的二进制发行版不包含本修改版新增的健康度功能。构建方式见下方“源码运行”。

### 🖥️ 源码运行

```bash
go run ./internal/cmd/prepare-assets
go run . -f ./config/config.yaml
```

首次从源码运行或执行 `go test ./...` 前，先准备当前平台的内置 Node.js 和 Sub-Store。上面的命令会下载固定版本、校验 SHA-256，并复用已经校验的本地资源。`make build` 会自动执行这一步，`make prepare-assets-all` 可提前准备所有发行平台的资源。

升级内置资源时，修改 `internal/cmd/prepare-assets/main.go`。升级 Node.js 需要更新 `nodeVersion` 和官方 `SHASUMS256.txt` 中对应的校验值。升级 Sub-Store 只需修改 `subStoreVersion`，构建工具会自动读取对应 GitHub Release 中 `sub-store.bundle.js` 的 SHA-256 并校验下载。

## 🔔 通知渠道配置（可选）
<details>
  <summary>展开查看</summary>

> **📦 支持 100+ 通知渠道**，通过 [Apprise](https://github.com/caronc/apprise) 发送通知。

### 🌐 Vercel 部署

1. 点击[**此处**](https://vercel.com/new/clone?repository-url=https://github.com/beck-8/apprise_vercel)部署 Apprise。
2. 部署后获取 API 链接，如 `https://testapprise-beck8s-projects.vercel.app/notify`。
3. 建议为 Vercel 项目设置自定义域名`diydomain.com`（国内访问 Vercel 可能受限）。

### 🐳 Docker 部署

> **⚠️ 注意：** 不支持 arm/v7。

```bash
# 基础运行
docker run --name apprise -p 8000:8000 --restart always -d caronc/apprise:latest

# 使用代理运行
docker run --name apprise \
  -p 8000:8000 \
  -e HTTP_PROXY=http://192.168.1.1:7890 \
  -e HTTPS_PROXY=http://192.168.1.1:7890 \
  --restart always \
  -d caronc/apprise:latest
```

### 📝 配置文件中配置通知

```yaml
# 填写搭建的apprise API server 地址
# https://notify.xxxx.us.kg/notify
apprise-api-server: "https://diydomain.com/notify"
# 填写通知目标
# 支持100+ 个通知渠道，详细格式请参照 https://github.com/caronc/apprise
recipient-url: 
  # telegram格式：tgram://{bot_token}/{chat_id}
  # - tgram://xxxxxx/-1002149239223
  # 钉钉格式：dingtalk://{Secret}@{ApiKey}
  # - dingtalk://xxxxxx@xxxxxxx
# 自定义通知标题
notify-title: "🔔 节点状态更新"
```
</details>

## 💾 保存方法配置

> **⚠️ 注意：** 选择保存方法时，请更改 `save-method` 配置。

- **本地保存**：保存到 `./output` 文件夹。
- **R2**：保存到 Cloudflare R2 [配置方法](./doc/r2.md)。
- **Gist**：保存到 GitHub Gist [配置方法](./doc/gist.md)。
- **WebDAV**：保存到 WebDAV 服务器 [配置方法](./doc/webdav.md)。
- **S3**：保存到 S3 对象存储。

## 📲 订阅使用方法

> **💡 提示：** 内置 Sub-Store，可生成多种订阅格式；高级玩家可DIY很多功能

**🚀 通用订阅**
```bash
# 通用订阅
http://127.0.0.1:8299/download/sub

# URI 订阅
http://127.0.0.1:8299/download/sub?target=URI

# Mihomo/ClashMeta
http://127.0.0.1:8299/download/sub?target=ClashMeta

# Clash
http://127.0.0.1:8299/download/sub?target=Clash

# V2Ray
http://127.0.0.1:8299/download/sub?target=V2Ray

# ShadowRocket
http://127.0.0.1:8299/download/sub?target=ShadowRocket

# Quantumult
http://127.0.0.1:8299/download/sub?target=QX

# Sing-Box
http://127.0.0.1:8299/download/sub?target=sing-box

# Surge
http://127.0.0.1:8299/download/sub?target=Surge

# Surfboard
http://127.0.0.1:8299/download/sub?target=Surfboard
```

**🚀 Mihomo/Clash 订阅（带规则）：**
> 默认使用 `https://raw.githubusercontent.com/beck-8/override-hub/refs/heads/main/yaml/ACL4SSR_Online_Full.yaml` 覆写  
可在配置中更改 `mihomo-overwrite-url`。
```bash
http://127.0.0.1:8299/api/file/mihomo
```

## 🌐 内置端口说明
> subs-check本身会在测试完后保存三个文件到output目录中；output目录中的所有文件会被8199端口提供文件服务

| 服务地址                        | 格式说明                | 来源说明|
|-------------------------------|-------------------|----|
| `http://127.0.0.1:8199/sub/all.yaml`   | Clash 格式节点 |由subs-check直接生成|
| `http://127.0.0.1:8199/sub/mihomo.yaml`| 带分流规则的 Mihomo/Clash 订阅 |从上方sub-store转换下载后提供|
| `http://127.0.0.1:8199/sub/base64.txt` | Base64 格式订阅 |从上方sub-store转换下载后提供|
| `http://127.0.0.1:8199/export/surge` 等 | Surge / Loon / Quantumult X / Shadowrocket / Stash / Surfboard / Egern / Clash.Meta / Clash / sing-box / URI 订阅 |在 Web 控制面板生成后提供|

> 检测结果与导出订阅：检测完成后，点击控制面板里的「测速」卡片进入 `/admin/results`，可以筛选、排序本轮节点（协议、服务器、SNI、TLS/UDP、流媒体解锁、速度），并按客户端生成订阅链接。
> - 只有在控制面板（需要 API 密钥）生成过的格式才能通过 `/export/<格式>` 访问，公开访问不会触发 sub-store 转换
> - 生成过的格式每轮检测完成后自动更新，程序重启后继续有效；在「导出订阅」中停用后链接失效
> - 需要启用 sub-store（`sub-store-port`）
> - 结果快照和生成的订阅保存在配置文件所在目录的 `cache/` 下（Docker 挂载的 `/app/config` 会一并持久化），文件含节点凭据，请勿公开该目录

## 🗺️ 架构图
<details>
  <summary>展开查看</summary>

```mermaid
graph TD
    A[订阅链接] -->|获取订阅链接| B[subs-check]
    subgraph subs-check 处理流程
        B -->|转成 YAML 格式| B1[节点去重]
        B1 -->|去除冗余节点| B2[测活]
        B2 -->|节点可用| B3[流媒体+重命名]
        B2 -->|节点不可用| X[丢弃]
        B3 -->|filter 通过| B4[测速]
        B3 -->|filter 不通过| X[丢弃]
        B4 -->|测速达标| B5[生成 all.yaml]
        B4 -->|测速不达标| X[丢弃]
    end
    B5 -->|保存到 output 目录| C[output 目录]
    B5 -->|上传 all.yaml| D[sub-store]
    C -->|保存到各位置| H1[R2/Gist/WebDAV/S3]
    H1 -->|存储完成| H2[发送消息通知]
    D -->|提供订阅转换服务| E[sub-store 转换服务]
    subgraph sub-store 独立功能
        E -->|生成配置文件| E1[mihomo.yaml, base64.txt]
        E -->|其他格式转换| E2[Clash, V2Ray, ShadowRocket 等]
        E -->|订阅分享| E3[分享订阅链接]
    end
    E1 -->|保存到 output 目录| C
    C -->|文件服务| F[8199 端口: /sub]
    B -->|Web 管理| G[8199 端口: /admin]
``` 

</details>

## 📄 许可证

本修改版继续按 **GNU General Public License v3.0（GPL-3.0）** 分发，仓库根目录的 `LICENSE` 保留上游原文。上游项目 [`beck-8/subs-check`](https://github.com/beck-8/subs-check) 和健康度算法来源 [`appshubcc/Bettbox`](https://github.com/appshubcc/Bettbox) 均为 GPL-3.0。

- 修改版仓库：<https://github.com/whsiny/subs-check-health>
- 第三方来源、移植范围和修改说明：[THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md)
- 若对外分发二进制或容器镜像，请同时提供对应完整源码并保留本许可证与署名。

## 🙏 鸣谢
[cmliu](https://github.com/cmliu)、[Sub-Store](https://github.com/sub-store-org/Sub-Store)、[bestruirui](https://github.com/bestruirui/BestSub)、[1password](https://1password.com/)、[ipinfo.io](https://ipinfo.io/)

## ⭐ Star History

[![Stargazers over time](https://starchart.cc/beck-8/subs-check.svg?variant=adaptive)](https://starchart.cc/beck-8/subs-check)

## ⚖️ 免责声明

本工具仅供学习和研究使用，使用者应自行承担风险并遵守相关法律法规。

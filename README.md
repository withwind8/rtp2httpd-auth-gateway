# rtp2httpd-auth-gateway

给 [`rtp2httpd`](https://github.com/stackia/rtp2httpd) 套一层带认证的反向代理网关：所有页面、`/status` API、播放器和 HTTP 视频流都必须先通过认证，适合放在 HTTPS 反向代理之后做公网访问。

- **极小镜像**：Go 编写、仅用标准库，编译为单个静态二进制；`scratch` 镜像只含二进制与 CA 证书，约 8 MB，启动毫秒级。
- **不改 rtp2httpd**：直接兼容官方镜像，`rtp2httpd` 继续只监听内网，升级只需换 tag。
- **流式转发**：不做整段缓冲，MPEG-TS / HLS / SSE 边收边发。
- **两级权限**：
  - **完整权限**（密码登录后的会话 Cookie，或 HTTP Basic）：可访问 `/status`（含踢人、重载配置等管理 API）、`/player`、任意流和播放列表。
  - **播放令牌 `gw_token`**（由密码派生，播放列表会自动带上）：**只读**，只能访问 `/playlist.m3u`、EPG 以及播放列表里列出的频道；访问 `/status`、管理 API、`/player` 一律 `403`。错误令牌返回 `401`，不泄露任何路径信息。
- **防爆破**：登录表单和 Basic 认证共用按 IP 的失败计数，连续失败后返回 `429 + Retry-After`。
- **播放列表自动重写**：rtp2httpd 输出的内网地址与 `x-tvg-url` 全部改写为客户端看到的公网 HTTPS 地址，并附加 `gw_token`，外部播放器导入即可播；`tvg-logo` 等外链保持不变。
- **日志脱敏**：访问日志为 JSON 行，只记录路径，不含 query，不会落盘 `gw_token` 或密码。

## 与 rtp2httpd 内置 `r2h-token` 的对比

rtp2httpd 自带全局 `r2h-token`（query / Cookie / User-Agent 三选一），适合“挡住陌生扫描”这一层；本项目补充的是面向公网的家庭/个人使用体验与更细的权限控制。两者可以叠加使用。

| 能力 | rtp2httpd 内置 `r2h-token` | 本项目（认证网关） |
| --- | --- | --- |
| 认证方式 | 单个全局 token，可放在 query、Cookie 或 User-Agent | 登录页会话 Cookie、HTTP Basic；另派生出只读播放令牌 |
| 权限粒度 | 持有即全权限，所有页面、API、流一视同仁 | 管理面仅完整登录可访问；播放令牌只允许播放列表、EPG 与列表内频道 |
| 播放列表适配 | 不修改 M3U，播放器需自行携带 token | 自动把 M3U 改写到公网地址并追加 `gw_token`，导出即用 |
| 防爆破 | 无 | 按 IP 统计登录/Basic 失败次数，超限锁定并返回 `429` |
| 会话管理 | 无状态 token | 无状态 HMAC 会话 Cookie，改密码后全部失效；支持退出登录 |
| 转发头清洗 | 不涉及 | 剥离客户端 `Authorization`、`Cookie`、`X-Forwarded-*`，剥离上游 `Set-Cookie`，改写内网 `Location` |
| 访问日志 | 常规访问日志 | JSON 行，只记录路径，不记录 query 与凭据 |
| 部署方式 | 修改 `rtp2httpd.conf` | 独立容器，无需改 rtp2httpd；可选注入 `r2h-token` 作为第二道防线 |
| 使用成本 | 最轻量 | 多一个容器与一次回环转发（开销可忽略） |

如果只需要最简单的“一把钥匙”，`r2h-token` 已经够用；如果需要登录页、播放链接只读隔离、防爆破、给不支持自定义请求头的播放器导出播放列表，用本项目。也可以两者同时启用：网关在前负责登录与分权，向上游自动携带 `r2h-token`。

## 工作方式

```
                        HTTPS (公网)
 浏览器 / 播放器  ─────────────────────▶  HTTPS 反向代理 (nginx / Caddy / DSM)
                                              │  仅内网 / 回环 HTTP
                                              ▼
                                 rtp2httpd-auth-gateway :8080
                          ┌───────────────────┼────────────────────┐
                   /login /logout      认证通过：转发 + 清洗头      /playlist.m3u
                          ▼                   ▼                    ▼
                        无上游            rtp2httpd :5140       拉取并改写为
                                       （仅绑 LAN，可选 r2h-token）  公网地址 + gw_token
```

- 网关对上游请求做清洗：移除客户端的 `Authorization`、`Cookie`、`X-Forwarded-*`，以 `Host: <上游>` 转发；配置了 `UPSTREAM_TOKEN` 时注入 `Cookie: r2h-token=...`。
- 上游响应里的 `Set-Cookie` 一律不返回给客户端；指向内网地址的 `Location` 会改写为公网地址。
- 播放列表里的 token 由 `AUTH_PASSWORD` 确定性派生：**改密码会同时作废所有会话和所有已导出的播放列表/流地址**。

## 快速开始

### Docker Compose

```bash
# 1. 准备密码文件（不要写进 git；.gitignore 已忽略 secrets/）
mkdir -p secrets
printf '%s' '换成你的强密码' > secrets/auth_password
chmod 400 secrets/auth_password
# 容器内以 uid 1000 运行，确保该文件对 uid 1000 可读：
sudo chown 1000:1000 secrets/auth_password

# 2. 构建并启动
docker compose up -d --build
docker compose ps
```

`docker-compose.yml` 中的 `UPSTREAM_URL` 默认指向 `http://192.168.1.10:5140`，按你的 rtp2httpd 实际地址修改。默认只映射 `127.0.0.1:18080`，供同机的 HTTPS 反向代理访问。

构建时可通过 `GO_IMAGE` 指定 Go 镜像源（例如内网镜像仓库）：

```bash
GO_IMAGE=registry.example.com/library/golang:1.23-alpine docker compose up -d --build
```

### 预构建镜像

CI 会把多架构镜像（`linux/amd64`、`linux/arm64`）发布到 GitHub Container Registry：

```bash
docker pull ghcr.io/withwind8/rtp2httpd-auth-gateway:latest
```

配合 `docker run` 使用（注意挂载的密码文件需 uid 1000 可读）：

```bash
docker run -d --name rtp2httpd-auth-gateway --restart unless-stopped \
  -p 127.0.0.1:18080:8080 \
  -e UPSTREAM_URL=http://192.168.1.10:5140 \
  -e AUTH_USER=iptv \
  -e AUTH_PASSWORD_FILE=/run/secrets/auth_password \
  -v "$PWD/secrets/auth_password:/run/secrets/auth_password:ro" \
  --read-only --cap-drop ALL --security-opt no-new-privileges:true \
  ghcr.io/withwind8/rtp2httpd-auth-gateway:latest
```

### 验证

```bash
curl -i http://127.0.0.1:18080/status                         # 401 + WWW-Authenticate: Basic
curl -i -u iptv:你的密码 http://127.0.0.1:18080/status        # 200
curl -s -u iptv:你的密码 http://127.0.0.1:18080/playlist.m3u | head -3
```

## 接入 HTTPS 反向代理

### 方式 A（推荐）：已有 HTTPS 反代

把反代指向 `http://127.0.0.1:18080`（同机）或网关所在机器的内网地址（反代在别的机器，需把 compose 端口改成 `<网关内网IP>:18080:8080`）。

nginx 要点（**必须关闭缓冲**，否则视频流延迟和磁盘占用会变大）：

```nginx
server {
    listen 443 ssl http2;
    server_name iptv.example.com;
    ssl_certificate     /path/fullchain.pem;
    ssl_certificate_key /path/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:18080;
        proxy_http_version 1.1;
        proxy_set_header Host              $http_host;    # 保留端口，播放列表才能生成正确地址
        proxy_set_header X-Forwarded-Host  $http_host;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Real-IP         $remote_addr;
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_read_timeout 86400s;
        gzip off;
    }
}
```

Caddy 示例：

```caddy
iptv.example.com {
    reverse_proxy 127.0.0.1:18080
}
```

群晖 DSM 反向代理（控制面板 → 登录门户 → 应用程序门户 → 反向代理服务器）：来源 HTTPS / 主机名 `iptv.example.com` / 端口按你对外映射的端口，目的地 HTTP / `localhost` / `18080`，证书选覆盖该域名的证书即可。DSM 生成的配置会传 `Host $http_host`、`X-Forwarded-For`、`X-Forwarded-Proto`，且系统 `nginx.conf` 已全局设置 `proxy_buffering off`，可直接流式播放；它不传 `X-Forwarded-Host`，网关会自动回退到 `Host`，无需额外配置。

网关按以下优先级推导播放列表里的公网地址：`PUBLIC_BASE_URL` → `X-Forwarded-Proto` + `X-Forwarded-Host` → `X-Forwarded-Proto` + `Host`。反代若改写了主机头或端口，建议直接固定 `PUBLIC_BASE_URL=https://iptv.example.com`。

### 方式 B：网关自己终结 TLS

```yaml
ports:
  - "8443:8443"
environment:
  PORT: "8443"
  TLS_CERT_FILE: "/certs/fullchain.pem"
  TLS_KEY_FILE: "/certs/privkey.pem"
volumes:
  - ./certs:/certs:ro
```

证书私钥需要容器内 uid 1000 可读（或在 compose 里临时设置 `user: "0:0"`）。公网只映射这一个端口，不要暴露 `8080/18080`。

## 客户端使用

| 场景 | 做法 |
| --- | --- |
| 浏览器 | 打开 `https://iptv.example.com/` → 跳转 `/login` 输入用户名密码 → 回到内置 `/player`；会话 Cookie 默认 7 天（`SESSION_TTL_SECONDS`） |
| VLC / PotPlayer 等支持 Basic 的播放器 | 打开 `https://iptv.example.com/playlist.m3u`，弹出认证框时输入 `AUTH_USER` / 密码 |
| 只认 URL、不方便带认证头的播放器 | 用浏览器或 `curl -u 用户名:密码 https://iptv.example.com/playlist.m3u -o iptv.m3u` 导出播放列表：里面每条频道地址都已带 `?gw_token=...`，导入即可播放 |
| ffmpeg / 调试 | `ffmpeg -i "https://iptv.example.com/playlist.m3u"` 不直接支持；请先导出 m3u，或使用 `-headers "Authorization: Basic ..."` 请求单条流 |

`gw_token` 等同于“只能看直播”的只读凭证：拿到它的人无法打开 `/status`、踢人、重载配置或使用 `/player`，但**可以消耗你的上行带宽**。请像对待密码一样对待导出的播放列表，泄露后更换 `AUTH_PASSWORD` 并重启网关即可全部失效。

## 配置项

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `AUTH_USER` | `iptv` | 登录用户名（不能含空格或 `:`） |
| `AUTH_PASSWORD` / `AUTH_PASSWORD_FILE` | 必填 | 登录密码，至少 8 位。推荐 `_FILE`，二选一 |
| `UPSTREAM_URL` | `http://127.0.0.1:5140` | rtp2httpd 地址（`http://` 或 `https://`，可带路径前缀） |
| `UPSTREAM_TOKEN` / `UPSTREAM_TOKEN_FILE` | 空 | 可选。rtp2httpd 配置了 `r2h-token` 时填同一个值，网关会按请求注入 Cookie |
| `PUBLIC_BASE_URL` | 空 | 可选。固定播放列表里的公网地址（如 `https://iptv.example.com`），留空则按请求头推导 |
| `LISTEN_HOST` / `PORT` | `0.0.0.0` / `8080` | 容器内监听地址与端口 |
| `TLS_CERT_FILE` / `TLS_KEY_FILE` | 空 | 同时设置后网关直接以 HTTPS 提供服务 |
| `SESSION_TTL_SECONDS` | `604800`（7 天） | 登录会话有效期 |
| `COOKIE_NAME` | `iptv_session` | 会话 Cookie 名 |
| `COOKIE_SECURE` | `auto` | `auto`=请求为 HTTPS（含 `X-Forwarded-Proto: https`）时加 `Secure`；也可 `always` / `never` |
| `TOKEN_PARAM` | `gw_token` | 播放令牌的 query 参数名 |
| `TRUST_PROXY` | `true` | 信任反代传入的 `X-Forwarded-*`（取 `X-Forwarded-For` 最右一项作为客户端 IP）。网关直接暴露给客户端时应设为 `false` |
| `LOGIN_MAX_ATTEMPTS` | `5` | 窗口内允许的连续密码错误次数，达到后锁定 |
| `LOGIN_WINDOW_SECONDS` | `900` | 失败计数窗口 |
| `LOGIN_LOCKOUT_SECONDS` | `900` | 锁定时长 |
| `PLAYLIST_CACHE_SECONDS` | `60` | 播放令牌允许的频道路径缓存时间；刷新 `/playlist.m3u` 会立即更新 |
| `UPSTREAM_TIMEOUT_MS` | `8000` | 拉取上游播放列表的超时 |
| `AUTH_REALM` | `rtp2httpd` | `401 WWW-Authenticate` 的 realm |

## 与 rtp2httpd 的配合与加固

- rtp2httpd 继续按原有方式只绑内网地址：`[bind] <内网IP> 5140`，**不要**把 5140 映射到公网。网关是唯一对外面。
- 可选纵深防御：在 `rtp2httpd.conf` 的 `[global]` 加 `r2h-token = <随机串>`，网关设置 `UPSTREAM_TOKEN`。这样即使局域网里有人直接访问 5140 也需要 token；注意这会让“直连 5140”的旧播放列表/设备失效，需要改为走网关。改完重载 rtp2httpd 生效。
- 不要在 rtp2httpd 里配置 `hostname` 检查（网关转发时 `Host` 是上游地址），公网主机名由网关与反代负责。
- 不需要给 rtp2httpd 开 `xff`：网关已经用 `X-Forwarded-For / X-Forwarded-Proto / X-Forwarded-Host` 提供真实信息，且自行重写播放列表；需要状态页显示真实客户端 IP 时再把上游 `xff = yes` 打开。
- 播放列表更新：保持原来的 `external-m3u` 生成/覆盖流程；网关在 `PLAYLIST_CACHE_SECONDS` 内取缓存供令牌校验，重新拉取 `/playlist.m3u` 会刷新缓存。

## 安全说明

- 公网只暴露 HTTPS 反代端口，且反代到网关这一段应在回环/可信内网，或使用方式 B 的 TLS。Basic 凭据是 Base64，不是加密；明文 HTTP 链路会被窃听。
- 密码校验、会话签名校验、令牌比较全部使用恒定时间比较；会话 Cookie 为 `HttpOnly; SameSite=Lax`，HTTPS 下自动带 `Secure`；无状态 HMAC 会话，不落盘。
- 播放令牌由密码经 PBKDF2-HMAC-SHA256 派生，再通过 HMAC 区分会话密钥与播放令牌；修改密码会让两者同时失效。
- 登录页与网关生成的响应带 `Cache-Control: no-store`、CSP、`X-Frame-Options: DENY`；登录后的 `next` 参数只允许站内绝对路径，防止开放重定向。
- 访问日志为 JSON 行（stdout），只包含路径（不含 query），不记录密码、Cookie、`gw_token` 或上游 token。
- 限制与边界：单用户；无 2FA / OIDC；令牌放在 URL 中（这是为了让不支持认证头的播放器可用，HTTPS 下可接受）；`/status` 在完整登录后可达，若不希望公网管理可另外在反代层限制该路径。
- 播放令牌的权限校验依赖 `/playlist.m3u` 的频道路径列表；如果上游播放列表拉不到且没有缓存，令牌请求会得到 `503`（失败关闭）。

## 开发与测试

需要 Go 1.23 及以上版本，无第三方依赖：

```bash
gofmt -l .
go vet ./...
go test ./...          # 16 项测试：认证/限流/会话/播放列表改写/令牌分权/流式转发/日志脱敏
go build -o rtp2httpd-auth-gateway .
```

测试使用 `httptest` 起一个假的 rtp2httpd，覆盖：未认证拦截、登录与 Cookie 属性、爆破锁定、Basic 清洗转发、上游头注入、播放列表重写与 EPG、令牌只读边界、改密轮换令牌、缓存 TTL、分块流式转发、日志不泄露 token 等。

### 目录结构

```
main.go           入口、健康检查、优雅退出
config.go         环境变量解析与校验、密钥派生
auth.go           恒定时间比较、HMAC 会话、Cookie、Basic 解析
ratelimit.go      按 IP 的登录失败限流
playlist.go       M3U 重写与路径提取
server.go         HTTP 路由、认证决策、代理与播放列表处理
server_test.go    端到端测试
```

### 构建镜像与 CI

```bash
docker build -t rtp2httpd-auth-gateway .
```

`Dockerfile` 为多阶段构建：`golang:1.23-alpine` 编译静态二进制，最终 `scratch` 镜像仅包含该二进制与 CA 证书。

GitHub Actions：

- `.github/workflows/ci.yml`：格式检查、`go vet`、`go test -race`、静态二进制构建。
- `.github/workflows/docker.yml`：构建 `linux/amd64` 与 `linux/arm64` 镜像；推送到 `main` 时发布 `main` / `latest` / `sha-*`，推送 `v*` 标签时发布语义化版本标签，PR 仅构建不推送，推送到 GHCR。

## 许可

[MIT](LICENSE)。本项目不包含、不修改 rtp2httpd 的任何代码；rtp2httpd 本身以 GPL-2.0 发布。

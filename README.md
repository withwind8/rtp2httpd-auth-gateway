# rtp2httpd-auth-gateway

给 [`rtp2httpd`](https://github.com/stackia/rtp2httpd) 套一层带认证的反向代理网关：所有页面、`/status` API、播放器和 HTTP 视频流都必须先通过认证，适合放在 HTTPS 反向代理之后做公网访问。

- **零依赖**：只用 Node.js 标准库，无 `npm install`，镜像小、启动快。
- **不改 rtp2httpd**：直接兼容官方镜像，`rtp2httpd` 依旧只监听局域网地址或内网，升级只需换 tag。
- **流式转发**：不做整段缓冲，MPEG-TS / HLS / SSE 边收边发。
- **两级权限**：
  - **完整权限**（密码登录后的会话 Cookie，或 HTTP Basic）：可访问 `/status`（含踢人、重载配置等管理 API）、`/player`、任意流和播放列表。
  - **播放令牌 `gw_token`**（由密码派生，播放列表会自动带上）：**只读**，只能访问 `/playlist.m3u`、EPG 以及播放列表里列出的频道；访问 `/status`、管理 API、`/player` 一律 `403`。令牌对不上返回 `401`，不泄露任何路径信息。
- **防爆破**：登录表单和 Basic 认证共用按 IP 的失败计数，连续失败后返回 `429 + Retry-After`。
- **播放列表自动重写**：rtp2httpd 输出的 `http://内网IP:5140/...`、`x-tvg-url` 全部改写为客户端看到的公网 HTTPS 地址（如 `https://iptv.example.com/...`）并附加 `gw_token`，外部播放器导入即可播；`tvg-logo` 等外链保持不变。
- **日志脱敏**：访问日志只记录路径，不含 query，不会落盘 `gw_token` 或密码。

> 在 rtp2httpd v3.17.2（官方 `ghcr.io/stackia/rtp2httpd:latest`）上实测通过：211 频道播放列表、`/player`、`/status`、FCC 首包与 51zmt EPG 均可经网关访问。

## 为什么是「新项目 + 网关」，而不是给 rtp2httpd 提 PR？

| 角度 | 改 rtp2httpd 并提 PR | 本项目（网关包装） |
| --- | --- | --- |
| 架构 | 媒体转发服务里塞进 Web 登录/会话/限流，职责变重 | 认证与 TLS 终结属于网关层；媒体服务保持单一职责 |
| 开源惯例 | 上游已有全局 `r2h-token`（query / Cookie / User-Agent 三选一）并在文档中明确建议“前置 nginx/lucky/caddy”，登录页、会话 Cookie、Basic、分权 scope 大概率超出其维护意愿 | 独立版本、独立发布；上游升级只需改 `UPSTREAM_URL` / 镜像 tag，无需维护 C 补丁分支 |
| 安全 | 在 C 里新增认证子系统会扩大 TCB，C 字符串处理与内存安全风险要上游替你背 | 认证在内存安全的运行时里用标准密码学原语实现；网关是唯一对外入口，上游只绑 LAN；`r2h-token` 可作为第二道防线由网关自动注入 |
| 简单性 | 需要读 C 源码、编译固件/二进制、走 PR review，周期不可控 | 一个容器、一个端口；播放列表重写、`/login`、`401 Basic`、`429` 开箱即用 |
| 代价 | 无额外进程 | 多一个容器与内网回环转发（开销可忽略）；本项目自身也需要维护（已带 16 项自动化测试） |

如果你更偏好成熟组件，也可以用 Caddy / nginx 的 Basic Auth 直接挡在前面；本项目的额外价值是会话登录页、播放列表自动追加 `gw_token`、管理面与播放面分权以及登录限流，并且仍可叠在 Caddy / nginx 之后。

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

- 网关对上游请求做清洗：移除客户端的 `Authorization`、`Cookie`、`X-Forwarded-*`，以 `Host: <上游>` 转发；配置了 `UPSTREAM_TOKEN` 时注入 `Cookie: r2h-token=...`（rtp2httpd 会识别 Cookie 形式，并自动把它从转发给更上游的头里剔除）。
- 上游响应里的 `Set-Cookie` 一律不返回给客户端；指向内网地址的 `Location` 会改写为公网地址。
- 播放列表里的 token 由 `AUTH_PASSWORD` 确定性派生：**改密码会同时作废所有会话和所有已导出的播放列表/流地址**。

## 快速开始（Docker Compose）

```bash
# 1. 准备密码文件（不要写进 git；.gitignore 已忽略 secrets/）
mkdir -p secrets
printf '%s' '换成你的强密码' > secrets/auth_password
# 可选：chmod 600 secrets/auth_password（compose 的 secrets 会以 0444 挂载，容器内 node 用户可读）

# 2. 启动（如在国内，可在 .env 或环境变量里指定 NODE_IMAGE=docker.m.daocloud.io/library/node:22-alpine）
docker compose up -d --build
docker compose ps
```

默认监听 `127.0.0.1:18080`（只允许本机反代访问）。`UPSTREAM_URL` 默认 `http://192.168.1.100:5140`，按需在 `docker-compose.yml` 修改。

不用 compose 时：

```bash
docker build -t rtp2httpd-auth-gateway .
# 注意：容器内以 uid 1000 的 node 用户运行，挂载的密码文件需要 uid 1000 可读
sudo chown 1000:1000 secrets/auth_password && sudo chmod 400 secrets/auth_password
docker run -d --name rtp2httpd-auth-gateway --restart unless-stopped \
  -p 127.0.0.1:18080:8080 \
  -e UPSTREAM_URL=http://192.168.1.100:5140 \
  -e AUTH_USER=iptv \
  -e AUTH_PASSWORD_FILE=/run/secrets/auth_password \
  -v "$PWD/secrets/auth_password:/run/secrets/auth_password:ro" \
  --read-only --cap-drop ALL --security-opt no-new-privileges:true \
  rtp2httpd-auth-gateway
```

验证：

```bash
curl -i http://127.0.0.1:18080/status            # 401 + WWW-Authenticate: Basic
curl -i -u iptv:你的密码 http://127.0.0.1:18080/status   # 200
curl -s -u iptv:你的密码 http://127.0.0.1:18080/playlist.m3u | head -3
```

## 接入 HTTPS 反向代理

### 方式 A（推荐）：已有 HTTPS 反代

把反代指向 `http://127.0.0.1:18080`（同机）或 `http://192.168.1.100:18080`（反代在别的机器，需把 compose 端口改成 `192.168.1.100:18080:8080`）。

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

群晖 DSM 反向代理（控制面板 → 登录门户 → 应用程序门户 → 反向代理服务器）：来源 HTTPS / 主机名 `iptv.example.com` / 端口按你对外映射的端口（例如 5001），目的地 HTTP / `localhost` / `18080`，证书选覆盖该域名的证书即可。DSM 生成的配置会传 `Host $http_host`、`X-Forwarded-For`、`X-Forwarded-Proto`，且系统 `nginx.conf` 已全局设置 `proxy_buffering off`，可直接流式播放；它不传 `X-Forwarded-Host`，网关会自动回退到 `Host`，无需额外配置。

网关按以下优先级推导播放列表里的公网地址：`PUBLIC_BASE_URL` → `X-Forwarded-Proto` + `X-Forwarded-Host` → `X-Forwarded-Proto` + `Host`。反代若改写了主机头或端口，建议直接固定 `PUBLIC_BASE_URL=https://iptv.example.com:5001`。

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

证书私钥需要容器内 uid 1000 可读（或临时在 compose 里加 `user: "0:0"`）。公网只映射这一个端口，不要暴露 `8080/18080`。

## 客户端使用

| 场景 | 做法 |
| --- | --- |
| 浏览器 | 打开 `https://iptv.example.com:5001/` → 跳转 `/login` 输入用户名密码 → 回到内置 `/player`；会话 Cookie 默认 7 天（`SESSION_TTL_SECONDS`） |
| VLC / PotPlayer 等支持 Basic 的播放器 | 打开 `https://iptv.example.com:5001/playlist.m3u`，弹出认证框时输入 `AUTH_USER` / 密码 |
| 只认 URL、不方便带认证头的播放器 | 用浏览器或 `curl -u 用户名:密码 https://.../playlist.m3u -o iptv.m3u` 导出播放列表：里面每条频道地址都已带 `?gw_token=...`，导入即可播放 |
| ffmpeg / 调试 | `ffmpeg -i "https://iptv.example.com:5001/playlist.m3u"` 不直接支持；请先导出 m3u，或使用 `-headers "Authorization: Basic ..."` 请求单条流 |

`gw_token` 等同于“只能看直播”的只读凭证：拿到它的人无法打开 `/status`、踢人、重载配置或使用 `/player`，但**可以消耗你的上行带宽**。请像对待密码一样对待导出的播放列表，泄露后在环境变量里换一个 `AUTH_PASSWORD` 并重启网关即可全部失效。

## 配置项

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `AUTH_USER` | `iptv` | 登录用户名（不能含空格或 `:`） |
| `AUTH_PASSWORD` / `AUTH_PASSWORD_FILE` | 必填 | 登录密码，至少 8 位。推荐 `_FILE`，二选一 |
| `UPSTREAM_URL` | `http://192.168.1.100:5140` | rtp2httpd 地址（`http://` 或 `https://`，可带路径前缀） |
| `UPSTREAM_TOKEN` / `UPSTREAM_TOKEN_FILE` | 空 | 可选。rtp2httpd 配置了 `r2h-token` 时填同一个值，网关会按请求注入 Cookie |
| `PUBLIC_BASE_URL` | 空 | 可选。固定播放列表里的公网地址（如 `https://iptv.example.com:5001`），留空则按请求头推导 |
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

- rtp2httpd 继续按原有方式只绑 LAN 地址：`[bind] 192.168.1.100 5140`，**不要**把 5140 映射到公网。网关是唯一对外面。
- 可选纵深防御：在 `rtp2httpd.conf` 的 `[global]` 加 `r2h-token = <随机串>`，网关设置 `UPSTREAM_TOKEN`。这样即使局域网里有人直接访问 5140 也需要 token；注意这会让“直连 5140”的旧播放列表/设备失效，需要改为走网关（网关支持 `Cookie: r2h-token`，播放列表重写也会正常）。改完执行 `docker kill -s HUP rtp2httpd` 生效。
- 不要在 rtp2httpd 里配置 `hostname` 检查（网关转发时 `Host` 是上游地址），公网主机名由网关与反代负责。
- 不需要给 rtp2httpd 开 `xff`：网关已经用 `X-Forwarded-For / X-Forwarded-Proto / X-Forwarded-Host` 提供真实信息，且自行重写播放列表；需要状态页显示真实客户端 IP 时再把上游 `xff = yes` 打开。
- 播放列表更新：保持原来的 `external-m3u` 原地覆盖 + 重启/重载流程；网关在 `PLAYLIST_CACHE_SECONDS` 内取缓存供令牌校验，重新拉取 `/playlist.m3u` 会刷新。

## 安全说明

- 公网只暴露 HTTPS 反代端口，且反代到网关这一段应在回环/可信内网，或使用方式 B 的 TLS。Basic 凭据是 Base64，不是加密；明文 HTTP 链路会被窃听。
- 密码校验、会话签名校验、令牌比较全部使用恒定时间比较；会话 Cookie 为 `HttpOnly; SameSite=Lax`，HTTPS 下自动带 `Secure`；无状态 HMAC 会话，不落盘。
- 登录页与网关生成的响应带 `Cache-Control: no-store`、CSP、`X-Frame-Options: DENY`；登录后的 `next` 参数只允许站内绝对路径，防止开放重定向。
- 访问日志为 JSON 行（stdout），只包含路径（不含 query），不记录密码、Cookie、`gw_token` 或上游 token。
- 限制与边界：单用户；无 2FA / OIDC；令牌放在 URL 中（这是为了让不支持认证头的播放器可用，HTTPS 下可接受）；`/status` 在完整登录后可达，若不希望公网管理可另外在反代层限制该路径。
- 播放令牌的权限校验依赖 `/playlist.m3u` 的频道路径列表；如果上游播放列表拉不到且没有缓存，令牌请求会得到 `503`（失败关闭）。

## 开发与测试

```bash
node --version   # >= 20
node --test      # 16 项测试：认证/限流/会话/播放列表改写/令牌分权/流式转发/日志脱敏
```

测试使用内置 `http` 模块起一个假的 rtp2httpd，覆盖：未认证拦截、登录与 Cookie 属性、爆破锁定、Basic 清洗转发、上游头注入、播放列表重写与 EPG、令牌只读边界、改密轮换令牌、缓存 TTL、分块流式转发、日志不泄露 token 等。

```
src/
  server.js      HTTP 入口、路由、认证决策、代理与播放列表处理
  config.js      环境变量解析与校验、密钥派生
  auth.js        恒定时间比较、HMAC 会话、Cookie、Basic 解析
  ratelimit.js   按 IP 的登录失败限流
  playlist.js    M3U 重写与路径提取
test/
  gateway.test.js
```

## 许可

[MIT](LICENSE)。本项目不包含、不修改 rtp2httpd 的任何代码；rtp2httpd 本身以 GPL-2.0 发布。

# 架构：通用单端口 nginx 网关 + 可配置钩子

`wb-connect` 是**跨沙箱通用的反向代理与控制面**，不包含任何具体应用（dsh、wb2api、NextTodo 等）的知识。
应用仓库通过 **nginx 路由片段** 和 **edge-helper 钩子** 接入；本仓库只提供数据面、控制面与钩子引擎。

## 1. 目标

- 单端口（默认 3000）对外，由 nginx 做数据面。
- Go 只做控制面与轻量鉴权 helper，不代理大流量。
- 具体服务的路由、上游、自动登录、API key 注入都放在应用仓库（例如 `wbexec` 的 `services/`）。
- 首选用直连 WorkBuddy 分享链接；不默认使用 `*.kanou.ccwu.cc`、Cloudflare Tunnel 或 Worker 自定义域名。

## 2. 拓扑

```text
公网 https://<SANDBOX_HOST>/...?sharecode=...
  │
  ▼ WorkBuddy 分享网关（鉴权、WAF、Host 可能被改写为 127.0.0.1）
  │ :3000
  ▼
nginx（唯一公网端口，数据面）
  ├─ /                          → 127.0.0.1:3101  wbexec 状态 JSON
  ├─ /__exec /exec              → 127.0.0.1:3101  wbexec 命令执行
  ├─ /__upload /upload          → 127.0.0.1:3101  wbexec 上传
  ├─ /__download /download      → 127.0.0.1:3101  wbexec 下载
  ├─ /healthz                   → 127.0.0.1:3101  wbexec 健康检查
  ├─ /sw.js                     → 自销毁 Service Worker（防根作用域 SW 劫持）
  ├─ include ROUTES_DIR/*.conf  → 应用仓库提供的路由（由 wbstack 渲染占位符）
  └─ 其余                       → 404 JSON

edge-helper（127.0.0.1:3102，Go）
  ├─ GET /healthz               → 状态 JSON
  └─ GET <hook path>            → 按 EDGE_HOOKS_FILE 中声明的钩子处理
```

## 3. 可配置扩展点

### 3.1 nginx 路由片段：`ROUTES_DIR`

应用仓库提供 `ROUTES_DIR/*.conf`，由 `bin/wbstack render` 读取并渲染到状态目录的 `rendered-routes.d/`，
然后由 nginx 基础模板 `include`。片段里可以使用占位符：

- `@@SANDBOX_HOST@@`、`@@PUBLIC_SCHEME@@`
- `@@WB_PORT@@`、`@@WB_CONTROL_HOST@@`、`@@WB_CONTROL_PORT@@`
- `@@EDGE_HOST@@`、`@@EDGE_PORT@@`
- 以及配置文件里的任意 `KEY` → `@@KEY@@`（例如 `@@DSH_HOST@@`、`@@DSH_PORT@@`）

nginx 基础模板提供两个 upstream：

- `wbexec_upstream`（控制面）
- `edge_helper_upstream`（内部鉴权 helper）

路由片段可以自行声明 `auth_request` 子请求到 `edge_helper_upstream`，并注入 helper 返回的头。

### 3.2 edge-helper 钩子：`EDGE_HOOKS_FILE`

JSON 文件，结构为 `{"hooks": {"/_internal/...": {...}}}`。内置两种通用钩子：

| `type` | 作用 | 关键字段 |
| --- | --- | --- |
| `cookie-login` | 检查按 Host 哈希的 cookie；没有则读取 token 文件并 401 附带登录跳转地址 | `token_file`、`cookie_prefix`、`login_path`、`token_param`、`login_header`、`redirect_status`、`missing_status`、`cookie_host` |
| `json-header` | 从 JSON 文件取字段（或用环境变量覆盖），作为响应头返回给 nginx 注入上游请求 | `source_file`、`json_field`、`override_env`、`header`、`value_prefix` |

钩子不包含应用名；`cookie-login` 的 cookie 名规则为
`cookie_prefix + base64url(sha256(lowercase(hostOnly(cookie_host))))`，其中 `cookie_host` 缺省时依次取
`EDGE_PUBLIC_HOST`、`SANDBOX_HOST`、`127.0.0.1`。

示例见 `stack.env.example` 与 `tests/smoke_stack.py`（测试里用 mock 的 `/app/` 与 `/api` 验证两种钩子）。

## 4. 数据面行为

- `/sw.js` 固定返回自销毁 worker（清 cache + unregister），防止根作用域 Service Worker 劫持应用路由。
- 控制面 nginx 不缓冲请求；应用路由片段按需设置 `proxy_buffering off`、长超时、WebSocket upgrade。
- 分享网关会改写 `Host`。需要外部 Host 的上游应在路由片段里把 `Host`/`X-Forwarded-Host` 明确设为
  `@@SANDBOX_HOST@@`（例如 dsh 的 Origin 校验），不要直接透传 `$host`。

## 5. 仓库布局

| 路径 | 作用 |
| --- | --- |
| `connect/` | Go 模块：`cmd/wbexec`、`cmd/edge-helper`、`internal/wbexec`、`internal/edge` |
| `connect/bin/wbexec` | Linux 控制面二进制 |
| `connect/bin/edge-helper` | 回环鉴权 helper 二进制 |
| `edge/nginx.conf.tmpl` | nginx 基础模板（不含具体应用） |
| `edge/sw.js` | `/sw.js` 自销毁 worker |
| `bin/wbstack` | 渲染配置、管理 wbexec/edge-helper/nginx、健康检查与日志 |
| `stack.env.example` | 通用配置模板 |
| `scripts/build-go.sh` | 构建 Go 二进制（默认 Linux/amd64） |
| `scripts/bootstrap.sh` | 通用环境安装/启动（nginx + 构建 + wbstack） |
| `tests/smoke_stack.py` | WSL/Linux 冒烟测试 |

## 6. 使用

```bash
# 构建
bash scripts/build-go.sh

# 通用方式启动
python3 bin/wbstack --config /workspace/etc/wb.env start
python3 bin/wbstack --config /workspace/etc/wb.env status
python3 bin/wbstack --config /workspace/etc/wb.env stop
python3 bin/wbstack --config /workspace/etc/wb.env check
python3 bin/wbstack --config /workspace/etc/wb.env logs wbexec --lines 80
```

接入应用时，在配置里指定：

```ini
ROUTES_DIR=/workspace/workbuddy-exec/services/routes.d
EDGE_HOOKS_FILE=/workspace/workbuddy-exec/services/hooks.json
```

`wbstack` 会渲染 `ROUTES_DIR/*.conf` 到 `WB_STATE_DIR/rendered-routes.d/` 并启动 nginx。
配置项说明见 `stack.env.example`；Go 模块、钩子字段、控制面 API 细节见 `connect/README.md`。

## 7. 测试

```bash
# Go 单元测试
cd connect && go test ./... && go vet ./...

# WSL/Linux 冒烟测试（真实 nginx + 真实 Go 二进制 + mock 应用）
python3 tests/smoke_stack.py
```

冒烟测试覆盖：控制面 exec/upload/download、`/sw.js`、`cookie-login` 自动登录与 token 轮换、
`json-header` 注入与轮换、路由前缀剥离、WebSocket 升级头透传、未知路径 404。

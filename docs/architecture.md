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
  ├─ /__jobs /jobs              → 127.0.0.1:3101  wbexec 异步任务
  ├─ /__upload /upload          → 127.0.0.1:3101  wbexec 上传（流式、校验和）
  ├─ /__download /download      → 127.0.0.1:3101  wbexec 下载（Range）
  ├─ /__pack /pack              → 127.0.0.1:3101  wbexec 目录打包
  ├─ /__export /export          → 127.0.0.1:3101  wbexec 显式目录导出（清单+校验和）
  ├─ /__sync /sync              → 127.0.0.1:3101  wbexec 项目目录同步（rsync/rclone）
  ├─ /__capabilities            → 127.0.0.1:3101  wbexec 协议能力探测
  ├─ /healthz                   → 127.0.0.1:3101  wbexec 健康检查
  ├─ /sw.js                     → 自销毁 Service Worker（防根作用域 SW 劫持）
  ├─ /workbench/                → 静态工作台页面（edge/workbench，由 nginx 直接提供）
  ├─ /workbench/api/*           → 127.0.0.1:3103  wbstack workbench-api（只读 JSON）
  ├─ include RENDERED_SERVICES_DIR/*.conf → 服务清单生成的路由（由 wbstack 渲染）
  ├─ include ROUTES_DIR/*.conf  → 应用仓库提供的路由（由 wbstack 渲染占位符）
  └─ 其余                       → 404 JSON

edge-helper（127.0.0.1:3102，Go）
  ├─ GET /healthz               → 状态 JSON
  └─ GET <hook path>            → 按 EDGE_HOOKS_FILE 中声明的钩子处理

workbench-api（127.0.0.1:3103，bin/wbstack workbench-api）
  ├─ GET /healthz               → 状态 JSON
  ├─ GET /api/services          → services-index.json 服务入口
  ├─ GET /api/health            → 与 wbstack health 相同的 JSON
  ├─ GET /api/config            → 配置版本/状态
  └─ GET /api/diagnostics       → 与 wbstack diagnostics 相同的 JSON
```

## 3. 可配置扩展点

### 3.1 nginx 路由片段：`ROUTES_DIR`

应用仓库提供 `ROUTES_DIR/*.conf`，由 `bin/wbstack render` 读取并渲染到状态目录的 `rendered-routes.d/`，
然后由 nginx 基础模板 `include`。片段里可以使用占位符：

- `@@SANDBOX_HOST@@`、`@@PUBLIC_SCHEME@@`
- `@@WB_PORT@@`、`@@WB_CONTROL_HOST@@`、`@@WB_CONTROL_PORT@@`
- `@@EDGE_HOST@@`、`@@EDGE_PORT@@`
- 以及配置文件里的任意 `KEY` → `@@KEY@@`（例如 `@@DSH_HOST@@`、`@@DSH_PORT@@`）

nginx 基础模板提供三个 upstream：

- `wbexec_upstream`（控制面）
- `edge_helper_upstream`（内部鉴权 helper）
- `workbench_upstream`（工作台只读 JSON API）

路由片段可以自行声明 `auth_request` 子请求到 `edge_helper_upstream`，并注入 helper 返回的头。

### 3.2 服务清单：`SERVICES_FILE`

`SERVICES_FILE`（默认 `$WB_STATE_DIR/services.json`，不存在视为空清单）是 JSON 格式的服务目录。
当前为 schema 2（不兼容旧版单 `path` 的 schema 1）：

```json
{
  "schema": 2,
  "services": [
    {
      "name": "jupyter",
      "title": "Jupyter Lab",
      "public_paths": ["/jupyter/"],
      "upstream": "127.0.0.1:8888",
      "websocket": true,
      "health": {"type": "http", "url": "http://127.0.0.1:8888/api/status"},
      "auth": {"hook": "/_internal/jupyter-auth"},
      "route": {"mode": "generated"}
    },
    {
      "name": "weress",
      "title": "WeRSS",
      "public_paths": ["/"],
      "upstream": "127.0.0.1:8001",
      "route": {"mode": "manual"}
    }
  ]
}
```

- 必填顶层 `schema: 2` 与 `services` 列表；服务必填 `name`、`public_paths`（非空绝对路径数组）、`upstream`、
  `route.mode`；`title` 默认 `name`，`websocket` 默认 `false`，`health`/`auth` 可选。
- `route.mode = "generated"`：`wbstack render` 为每个 `public_paths` 生成一个前缀 `location` 写入
  `rendered-services.d/<name>.conf`（`proxy_pass`、`Host`/`X-Forwarded-*`，`websocket` 为真时透传
  `Upgrade`/`Connection`）；`auth.hook` 生成 `auth_request`，若该钩子在 `EDGE_HOOKS_FILE` 中声明且没有手写
  同名 location，渲染器自动生成 `rendered-services.d/_hooks.conf` 中的内部 location。生成型禁止根路径 `/`。
- `route.mode = "manual"`：只写入 `$WB_STATE_DIR/services-index.json` 供工作台展示，不生成 nginx 文件、
  不生成 hook location；服务路由继续由 `ROUTES_DIR/*.conf` 或 `ROOT_CONF_FILE` 提供，可以登记 `/`。
  `auth` 仅是展示元数据，不参与渲染。
- `$WB_STATE_DIR/services-index.json`（schema 2）条目字段：
  `name/title/public_paths/upstream/websocket/health/auth/route_mode/generated_route`；
  `manual` 条目的 `generated_route` 为 `null`，`generated` 为 `rendered-services.d/<name>.conf`。
- 手写 `ROUTES_DIR/*.conf` 与生成路由同时存在并一起参与重复 location 检查；生成的片段计入配置哈希，
  仅修改 `manual` 条目只更新索引，不改变 nginx 版本。
- `health` 目前只保存 `{"type": "http", "url": "..."}` 元数据，不做实际探测。
- 渲染前校验：JSON、`schema`、字段类型、重复 `name`、重复 `public_paths`（忽略末尾 `/`，含单服务内部重复）、
  非法 `route.mode`、生成型根路径、网关保留路径（`/healthz`、`/sw.js`、`/workbench`、`/_internal`、`/__*`
  与控制面别名）；多个服务允许共享同一上游端口。错误信息包含清单路径、`services[i]` 与相关服务名。
  校验/`nginx -t` 失败不影响运行中的 nginx。

### 3.3 edge-helper 钩子：`EDGE_HOOKS_FILE`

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
- 控制面 nginx 不缓冲请求；`/__jobs` 路由关闭代理缓冲并放宽读写超时；应用路由片段按需设置
  `proxy_buffering off`、长超时、WebSocket upgrade。
- 分享网关会改写 `Host`。需要外部 Host 的上游应在路由片段里把 `Host`/`X-Forwarded-Host` 明确设为
  `@@SANDBOX_HOST@@`（例如 dsh 的 Origin 校验），不要直接透传 `$host`。

### 4.1 异步任务（B1/B2/B4）

- `POST/GET /__jobs`、`GET /__jobs/<id>`、`GET /__jobs/<id>/logs`、`POST /__jobs/<id>/cancel`、
  `GET /__jobs/<id>/artifacts`、`GET /__jobs/<id>/artifacts/<name>`。
- 每个任务一个目录：`WB_JOBS_DIR/<id>/meta.json`（原子写入）和 `output.log`（完整合并日志）。
  默认 `WB_JOBS_DIR=$WB_STATE_DIR/jobs`。
- 进程内按 `WB_MAX_JOBS` 限制并发，超出排队；`WB_JOB_RETENTION` 限制保留的已结束任务数。
- 取消/超时复用进程组清理逻辑；`timeout` 默认 `WB_JOB_TIMEOUT`、上限 `WB_JOB_MAX_TIMEOUT`，
  与同步 `/__exec` 的超时配置分开。
- 重启后已完成任务可读；遗留的 `queued`/`running` 元数据标记为 `unknown`，不自动续跑。
- 列表/详情不返回请求 `env`；`env` 仅传给子进程，不落盘。
- `/__jobs/<id>/logs?follow=1` 为 SSE 实时日志：增量读取 `output.log` 并推送，事件 `id` 是字节偏移，
  支持 `?offset=` / `Last-Event-ID` 续读；已完成任务从文件回放，终态发送 `event: end` 后关闭。
  客户端断开或慢客户端只影响该 HTTP 连接，不阻塞任务写日志。
- 任务可声明 `artifacts`（路径或 `{path,name}`，相对任务 cwd）；成功任务结束时复制/硬链接到 `<jobDir>/artifacts/`，
  详情与列表接口返回名称、大小、SHA-256，经专用端点下载（支持 Range）；`WB_ARTIFACT_RETENTION` 控制保留的最近任务数。

### 4.2 文件传输（B3）

- 上传：服务端流式写同目录临时文件（64 KiB 块）并同步计算 SHA-256，支持请求头 `X-Upload-SHA256` / query `sha256`
  校验，成功后原子 `rename`；截断/校验失败清理临时文件，不会伪装成完整目标文件。
- 下载：`http.ServeContent` 提供 `Range`/`HEAD`/`Accept-Ranges` 与 206/416。
- 客户端 `client/wbexec.py`：上传以文件对象流式发送；下载使用 `.part` 临时文件并在中断后带 `Range` 续传。

### 4.3 目录打包（B4）

- `POST /__pack` JSON `{path, format?, output?}`，调用系统 `tar`/`gzip`/`zstd`，输出到临时文件后原子替换，
  返回路径、大小与 SHA-256；缺少工具或命令失败返回明确错误。

### 4.3.1 快照与导出（D1）

- `POST /__export`（别名 `/export`）JSON `{paths: [...], format?, output?}`；仅导出显式路径，拒绝空列表、
  重复/嵌套/重叠、文件系统根目录、重复 basename 与 `.wb-export` 保留名，不默认扫描沙箱。
- 归档顶层为各源 basename；内嵌 `.wb-export/manifest.json`（schema 1）与 `.wb-export/SHA256SUMS`
  （逐普通文件 SHA-256，兼容 `sha256sum -c`）。归档旁原子写出 `<archive>.manifest.json`（附加归档哈希/大小）
  与 `<archive>.sha256`；输出已存在返回 409，不覆盖。
- `tar`/`tar.gz` 由 Go 流式写出（不跟随目录内符号链接，特殊文件跳过并记录）；`tar.zst` 通过系统 `zstd`
  管道压缩。`WB_SNAPSHOT_TIMEOUT`（默认 600 秒）控制超时，取消/失败清理临时文件；不自动上传远端。
- 客户端 `client/wbexec.py --export <remote>... [--format ...] [--output <local>]` 调用该接口并下载归档及
  两个 sidecar；保留原有 `--upload`/`--download`/命令执行行为。

### 4.3.2 项目同步（D2）

- `POST /__sync`（别名 `/sync`）JSON `{path, remote, direction?, tool?, delete?, dry_run?, exclude?, config?, ssh_key?, ssh_port?, auth?}`；
  只同步单个项目目录，`direction` 默认 `push`（沙箱 → 远端），`pull` 为远端 → 沙箱，`path` 基于 `WB_WORKDIR`。
- 不实现同步协议：调用系统 `rsync`（默认）或 `rclone`（`tool` 可显式指定），缺失返回 `501`。地址适配：本地路径、
  `user@host:path`/`ssh://`（rsync over ssh，`BatchMode=yes`，`ssh_key`/`ssh_port`）、`host::module` 与 `rsync://`
  （`auth.password` 通过 `RSYNC_PASSWORD` 传入）、rclone `name:path`（`config` 或 `WB_SYNC_RCLONE_CONFIG`）、
  `s3://`/`gs://`/`sftp://`（生成 0600 临时 rclone 配置，用后清理，支持 `auth` 字段）。输出与响应脱敏
  URL 凭证和密码/密钥字段。
- 安全：默认不删除目标多余文件，`delete: true` 才镜像删除。`pull` 与本地目标 `push` 先写入同父目录
  `.wbsync-stage-*`（不删除时先复制目标现有内容），成功后再原子替换（旧目录短暂备份，替换失败回滚）；
  失败/超时/取消/清理暂存目录，目标目录保持原样。直接写远端时使用 rsync `--delay-updates`/
  `--delete-delay` 或 rclone 临时文件替换。`WB_SYNC_TIMEOUT`（默认 600 秒）限制单次同步，超时 `504`，取消 `408`。
- 返回结构化摘要：`{ok, tool, direction, path, remote, delete, dry_run, summary:{files, created, deleted,
  transferred_files, total_bytes, transferred_bytes, literal_bytes, speedup?, checks?}, output, duration_ms}`，
  解析 rsync `--stats` 与 rclone stats 行；`output` 为有界尾部日志。
- 客户端：`client/wbexec.py --sync <remote_path> --sync-to <target>` 或 `--sync-from <target>`，可选
  `--sync-tool`、`--sync-delete`、`--sync-dry-run`、`--sync-exclude`、`--sync-config`、`--sync-ssh-key`、
  `--sync-ssh-port`、`--json`。

### 4.4 压缩命令协议（B5）

- `POST /__exec`、`POST /__jobs` 可选 `cmd_gzip_base64`（UTF-8 命令的 gzip+base64），服务端直接解码执行；
  保留原始 `cmd` 兼容。解码失败/空命令/非 UTF-8/超过 1 MiB 返回 400。
- `GET /__capabilities` 与 `/healthz` 暴露 `protocol_version: 2` 与 `capabilities`；客户端据此自动选择协议，
  旧服务端回退到 shell 包装的 `cmd`，`WB_EXEC_PROTOCOL=legacy` 可强制旧协议。

### 4.5 浏览器工作台（C2）

- `edge/workbench/` 是纯静态 HTML/CSS/JS 页面（`index.html`、`style.css`、`app.js`），由 nginx 通过
  `location /workbench/` 的 `alias` 直接提供；`/workbench` 302 到 `/workbench/`。不依赖本地开发服务器或外部 CDN。
- 页面包含服务入口、栈服务与配置版本状态、异步任务列表与日志查看（SSE 实时跟随并可断线续读）、
  文件上传/下载、资源与网络诊断；关键操作失败时显示后端返回的 `error` 文本。
- 状态/诊断数据来自 `wbstack workbench-api`（`WB_WORKBENCH_BIND` 默认 `127.0.0.1`，
  `WB_WORKBENCH_PORT` 默认 `3103`），由 `wbstack start` 作为托管服务启动（PID `workbench.pid`、日志
  `workbench.log`、`/healthz`、`wbstack stop` 停止、SIGUSR1 重开日志）。它复用 `probe_services`、
  `config_state`、`diagnose`，不新增业务协议：
  - `/api/services`：`services-index.json`（`ok: true`、配置哈希、服务入口列表）。
  - `/api/health`：`wbstack health` 结构（services/config/logs/disk/system）。
  - `/api/config`：`config` 子对象。
  - `/api/diagnostics?network=1&timeout=5`：`wbstack diagnostics` 结构；`network=0/false` 跳过网络探测；
    非法 `network`/`timeout` 返回 `400` JSON，未知路径 `404`，非 GET/HEAD `405`。
- 页面中的任务、上传、下载仍直接调用已有的 `/__jobs`、`/__upload`、`/__download` 接口；设置
  `WB_EXEC_TOKEN` 时可在页面填写令牌（只保存在当前标签页 `sessionStorage`）。
- nginx 的 `/workbench/`、`/workbench/api/` 响应带 `X-WB-Config` 配置版本头；`workbench-api` 只监听回环。

## 5. 配置版本、热加载与状态

- 渲染结果由 `bin/wbstack` 计算 SHA-256 版本号，覆盖 nginx 实际加载的文件集：
  `nginx.conf`、root conf（`ROOT_CONF_FILE` 或内置默认）、`rendered-routes.d/*.conf`、
  `rendered-services.d/*.conf`。
- 模板在 `/sw.js` 与 `/healthz` 上带 `add_header X-WB-Config "@@CONFIG_HASH@@" always;`；
  nginx 加载后响应头即“生效版本”。
- `wbstack reload`：渲染 → `nginx -t` → 发送 SIGHUP → 轮询 `/sw.js` 的 `X-WB-Config` 直到等于新版本 →
  公网 `/healthz` 检查。校验失败或 reload 未生效时非零退出，旧配置继续服务；nginx 未运行时退化为 `start`。
- `wbstack start` 幂等：启动缺失进程；nginx 已在运行且 `X-WB-Config` ≠ 当前渲染版本时执行同样的热加载。
  `scripts/boot.sh` 每 30s 调用一次 `start`，因此配置变化最多 30s 内自动生效。
- `restart` 仍用于需要重启进程的场景：端口、`WB_EXEC_TOKEN`、传给 wbexec/edge-helper 的环境变量
  （如 `SANDBOX_HOST` 决定 cookie 名）。
- 状态文件 `WB_STATE_DIR/status.json`：`config_file`、`config_hash`、`rendered_at`、`applied_at`、
  `reload`（最近结果/耗时/错误）、`pids` 等，不含 token 或环境变量值；`wbstack health` 输出更多实时字段。
- `nginx -t` 报错里的渲染路径/行号会映射回源文件（`edge/nginx.conf.tmpl`、`ROUTES_DIR/<name>` 或清单中的服务）。

## 6. 渲染前检查

`build_config` 在写盘前检查 `ROUTES_DIR/*.conf` 与 root conf 的明显错误，并以 `文件:行` 报告：

- 未替换的 `@@KEY@@` 占位符（提示在配置里补 `KEY=...`）；`@@CONFIG_HASH@@` 仅允许出现在基础模板。
- 重复 `location`：跨文件、或与基础模板/root conf 的控制面 location（`/healthz`、`/sw.js`、`/__exec`、root `/` 等）冲突。
- 在 server 上下文中误用的 http/main/events 专用指令（如 `upstream`、`map`、`server`、`worker_processes`）。
- 花括号不配对、hooks 文件不是合法 JSON。
- `SERVICES_FILE` 清单错误（JSON/字段/schema 2、重复名称、重复 `public_paths`、生成型根路径、保留路径、
  与手写路由或模板的重复 location）；错误带清单来源、`services[i]` 与服务名。
- 警告（非致命）：非 `*.conf` 文件被忽略；`auth_request` 目标没有对应 location 或未在 hooks 文件声明。

最终仍以 `nginx -t` 为准；手写 `routes.d/*.conf` 继续可用。

## 7. 日志轮转与磁盘提醒

- 日志：`nginx-access`、`nginx-error`、`wbexec`、`edge`、`workbench`（`$WB_STATE_DIR/<name>.log`）。
- 达到 `WB_LOG_MAX_BYTES`（默认 5 MiB）后 rename 为 `.1`，历史依次后移，只保留 `WB_LOG_KEEP`（默认 3）个。
- 轮转后向属主进程发 `SIGUSR1`：nginx 重开日志；wbexec/edge-helper 通过 `internal/logfile` 重开日志文件，
  workbench-api 重开 `WB_LOG_FILE`（`WB_LOG_FILE` / `EDGE_LOG_FILE` 环境变量指定路径）。进程重启后继续写当前日志。
- 触发时机：每次 `wbstack start`（含 `boot.sh` 看护循环）以及 `wbstack rotate-logs [--force]`，不依赖 systemd/cron。
- `status` / `health` 输出日志总大小、上限估算与状态目录/工作目录/根文件系统剩余空间；
  `WB_DISK_MIN_FREE_MB`（默认 256）以下时 `status` 退出码非零并告警。

## 8. 诊断

`wbstack diagnostics [--summary] [--no-network] [--timeout N]` 输出 JSON（`checks` 每项含
`status: ok|fail|skipped`、`ms`，失败带 `error`）：

- 本地：`cpu`（核数/负载/cgroup 配额）、`memory`（/proc/meminfo + cgroup 限额）、`disk`、`inodes`、
  `ports`（`ss -lntup`，无 `ss` 时回退 `/proc/net/{tcp,tcp6,udp,udp6}`）、`processes`（nginx/wbexec/edge/workbench 状态、
  RSS、uptime）、`services`（从 `rendered-services.d`/`rendered-routes.d` 提取的字面量 `proxy_pass` 上游 TCP 探测）。
- 网络（可用 `--no-network` 跳过）：`dns`（`getent ahostsv4` 或带超时的 getaddrinfo）、`http`、`https`
  （`WB_DIAG_HTTP_URL` / `WB_DIAG_HTTPS_URL`，带超时）、`easytier`（EasyTier 类接口信息 + 可选
  `WB_EASYTIER_PEER` 的 host:port TCP 或 ICMP 探测）。
- 每项探测独立线程、独立超时（`WB_DIAG_TIMEOUT`）；单项异常只把该项标为 `fail`，不影响其他结果。
- 不输出环境变量值；只报告设置了哪些代理变量名；URL 中的 userinfo 会被去掉。
- Windows 开发环境缺少 `/proc`/`ss`/`getent` 时对应项为 `skipped`。

## 9. 仓库布局

| 路径 | 作用 |
| --- | --- |
| `connect/` | Go 模块：`cmd/wbexec`、`cmd/edge-helper`、`internal/wbexec`、`internal/edge`、`internal/logfile` |
| `connect/bin/wbexec` | Linux 控制面二进制 |
| `connect/bin/edge-helper` | 回环鉴权 helper 二进制 |
| `edge/nginx.conf.tmpl` | nginx 基础模板（不含具体应用） |
| `edge/sw.js` | `/sw.js` 自销毁 worker |
| `edge/workbench/` | 静态工作台页面（`index.html` / `style.css` / `app.js`） |
| `bin/wbstack` | 渲染配置、管理 wbexec/edge-helper/workbench-api/nginx、热加载、日志轮转、状态与诊断 |
| `stack.env.example` | 通用配置模板 |
| `scripts/build-go.sh` | 构建 Go 二进制（默认 Linux/amd64） |
| `scripts/bootstrap.sh` | 通用环境安装/启动（nginx + 构建 + wbstack） |
| `tests/smoke_stack.py` | WSL/Linux 冒烟测试 |
| `tests/test_wbstack.py` | `bin/wbstack` 跨平台单元测试 |

## 10. 使用

```bash
# 构建
bash scripts/build-go.sh

# 通用方式启动
python3 bin/wbstack --config /workspace/etc/wb.env start
python3 bin/wbstack --config /workspace/etc/wb.env status
python3 bin/wbstack --config /workspace/etc/wb.env health
python3 bin/wbstack --config /workspace/etc/wb.env reload
python3 bin/wbstack --config /workspace/etc/wb.env restart
python3 bin/wbstack --config /workspace/etc/wb.env stop
python3 bin/wbstack --config /workspace/etc/wb.env check
python3 bin/wbstack --config /workspace/etc/wb.env diagnostics --summary
python3 bin/wbstack --config /workspace/etc/wb.env logs wbexec --lines 80
python3 bin/wbstack --config /workspace/etc/wb.env rotate-logs
```

接入应用时，在配置里指定：

```ini
ROUTES_DIR=/workspace/workbuddy-exec/services/routes.d
EDGE_HOOKS_FILE=/workspace/workbuddy-exec/services/hooks.json
```

`wbstack` 会渲染 `ROUTES_DIR/*.conf` 到 `WB_STATE_DIR/rendered-routes.d/` 并启动 nginx。
浏览器打开 `https://<SANDBOX_HOST>/workbench/` 使用工作台页面。
配置项说明见 `stack.env.example`；Go 模块、钩子字段、控制面 API 细节见 `connect/README.md`。

## 11. 测试

```bash
# Go 单元测试
cd connect && go test ./... && go vet ./...

# wbstack 单元测试（跨平台，不需要 nginx）
python3 -m unittest discover -s tests -v

# WSL/Linux 冒烟测试（真实 nginx + 真实 Go 二进制 + mock 应用）
python3 tests/smoke_stack.py
```

冒烟测试覆盖：控制面 exec/upload/download、`/sw.js`、`cookie-login` 自动登录与 token 轮换、
`json-header` 注入与轮换、路由前缀剥离、WebSocket 升级头透传、未知路径 404，
以及 `reload` 生效/失败保留旧配置、版本响应头与 `status.json`、`PENDING` 状态、重复路由拒绝、
日志轮转与 `SIGUSR1` 重开、`diagnostics` 结构，以及工作台静态页面与 `workbench-api` 接口。

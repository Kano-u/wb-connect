# wb-connect

WorkBuddy 云端沙箱的**通用网络接入层**：一个 nginx 数据面 + 两个 Go 服务 + 一个 Python 启动器（含工作台 API）。
与具体业务解耦；业务仓库（如 `workbuddy-exec`）只通过 `routes.d/*.conf` 与 `hooks.json` 注入自己的路由和鉴权钩子。

## 组成

```text
公网 :3000
  ▼ nginx（唯一公网端口，按配置渲染 routes.d）
  ├─ 控制面 /__exec、/__jobs、/__upload、/__download、/__pack、/__export、/__sync、/__capabilities、/healthz → Go wbexec :3101
  ├─ /sw.js → 自销毁 Service Worker
  ├─ /_internal/<hook> → Go edge-helper :3102（cookie-login / json-header 钩子）
  ├─ /workbench/ → 静态工作台页面（nginx 直接提供 edge/workbench/）
  ├─ /workbench/api/ → wbstack workbench-api :3103（服务入口 / 状态 / 诊断 JSON）
  └─ 业务路由（ROUTES_DIR/*.conf 与服务清单生成路由，占位符 @@KEY@@ 从 wb.env 渲染）
```

| 路径 | 作用 |
| --- | --- |
| `bin/wbstack` | 渲染 nginx 配置 + 路由片段、启动/看护 nginx/wbexec/edge-helper/workbench-api、热加载、日志轮转与诊断 |
| `connect/` | Go 模块 `connect`：`cmd/wbexec`、`cmd/edge-helper`、`internal/wbexec`、`internal/edge`、`internal/logfile` |
| `edge/` | `nginx.conf.tmpl`、`sw.js` 模板、`workbench/` 静态工作台页面 |
| `client/wbexec.py` | 控制接口本地客户端（执行/上传/下载/导出/同步；异步任务直接调用 `/__jobs`） |
| `scripts/build-go.sh` | 构建 Go 二进制到 `connect/bin/` |
| `scripts/bootstrap.sh` | 通用首次部署：安装 nginx、写配置、构建、启动 |
| `tests/smoke_stack.py` | WSL/Linux 冒烟测试（真实起 nginx + 双 Go 服务） |
| `tests/test_wbstack.py` | `bin/wbstack` 单元测试（跨平台，不需要 nginx） |
| `stack.env.example` | 通用配置模板 |
| `docs/architecture.md` | 架构、配置、钩子/路由扩展说明 |

## 快速开始

依赖：Linux、nginx、python3、Go（仅构建时需要）。Windows 下用 WSL（`Ubuntu-24.04`）运行冒烟测试。

```bash
# 构建 Go 二进制（仓库已有 Linux/amd64 预编译二进制，可跳过）
bash scripts/build-go.sh

# WorkBuddy 部署推荐启动命令（前台看护；首次会自动 bootstrap）
bash scripts/boot.sh

# 或只启动一次
bash scripts/boot.sh once

# 也可手动首次部署（无业务路由）
SANDBOX_HOST=<sandbox>.app.workbuddy.host PUBLIC_SCHEME=https bash scripts/bootstrap.sh

# 管理（<env> = /workspace/etc/wb.env）
python3 bin/wbstack --config <env> status
python3 bin/wbstack --config <env> health          # 状态 JSON：服务 / 配置版本 / 日志 / 磁盘
python3 bin/wbstack --config <env> diagnostics     # 诊断 JSON：资源 / 端口 / 进程 / 业务上游 / 网络
python3 bin/wbstack --config <env> check
python3 bin/wbstack --config <env> render
python3 bin/wbstack --config <env> reload          # 校验并热加载 nginx
python3 bin/wbstack --config <env> restart         # 完整重启（改端口/令牌/服务 env 后使用）
python3 bin/wbstack --config <env> logs wbexec --lines 80
python3 bin/wbstack --config <env> rotate-logs     # 手动轮转日志（start 也会自动轮转）
```

`start` / `reload` / `restart` 的区别：

- `start`：幂等，启动缺失的进程；nginx 已在运行且配置版本有变化时自动热加载。`boot.sh` 的 30s 看护循环调用的就是它，
  因此改完 `routes.d` 或模板最多 30s 自动生效（也可以手动 `reload` 立即生效），日志轮转也在这一步自动进行。
- `reload`：重新渲染 → `nginx -t` 校验 → 向 nginx 发送 SIGHUP 热加载 → 检查公网 `/healthz` 与 `X-WB-Config` 版本头。
  校验失败不会影响正在运行的 nginx；nginx 未运行时退化为 `start`。不重启 wbexec / edge-helper。
- `restart`：先停后起。修改端口、`WB_EXEC_TOKEN`，或任何传给 wbexec/edge-helper 的环境变量
  （例如 `SANDBOX_HOST`，它决定 edge-helper 的 cookie 名）后需要 `restart`。

WorkBuddy 部署后在拿到分享链接前可能还不知道 `SANDBOX_HOST`，`bootstrap.sh` 会先用 `localhost` 生成配置；
拿到真实域名后修改 `/workspace/etc/wb.env` 的 `SANDBOX_HOST` 并执行 `wbstack restart` 即可。

## 异步任务（B1/B2）

长任务（编译、模型处理、长时间下载）使用 `/__jobs`，同步 `/__exec` 行为保持不变：

```bash
# 创建任务（立即返回 queued）
curl -sS "$BASE/__jobs" -H 'Content-Type: application/json' \
  -d '{"cmd":"make build","cwd":"/workspace/project","timeout":3600}'
# => {"ok":true,"id":"job-...","status":"queued"}

curl -sS "$BASE/__jobs/<id>"           # 状态/退出码/起止时间/输出路径
curl -sS "$BASE/__jobs/<id>/logs"      # 完整合并日志（stdout+stderr）
curl -N  "$BASE/__jobs/<id>/logs?follow=1"  # SSE 实时日志（id=字节偏移）
curl -sS "$BASE/__jobs"                # 任务列表（不暴露 env）
curl -sS -X POST "$BASE/__jobs/<id>/cancel"  # 取消 queued/running，杀掉整个进程组
```

- 每个任务目录 `$WB_JOBS_DIR/<id>/`（默认 `$WB_STATE_DIR/jobs/`）保存 `meta.json` 与 `output.log`。
- 配置项：`WB_MAX_JOBS`（并发数，默认 4，超出排队）、`WB_JOB_TIMEOUT`（默认 3600s）、
  `WB_JOB_MAX_TIMEOUT`（默认 86400s）、`WB_JOB_RETENTION`（保留数，默认 100）。
- 状态：`queued` / `running` / `succeeded` / `failed` / `timed_out` / `cancelled` / `unknown`。
  服务重启后已完成任务仍可读取；未完成任务启动时标记为 `unknown`，不会自动续跑。
- 请求里的 `env` 只传给子进程，不写入元数据，也不在列表/详情接口返回。
- 实时日志：`/__jobs/<id>/logs?follow=1` 返回 SSE（`text/event-stream`），事件 `id` 为已发送到的字节偏移；
  重连时带 `?offset=N` 或请求头 `Last-Event-ID: N` 从文件续读。已完成任务同样从文件回放，任务终态发送
  `event: end` 后关闭。客户端断开或读得慢不会停止任务，也不会丢日志。
- 请求体参数校验复用 `/__exec`；`WB_EXEC_TOKEN` 同样保护 `/__jobs*`。

## 文件传输（B3）

- 上传：客户端以文件对象流式请求（`Content-Length` 预先给出），服务端按 64 KiB 块写入目标同目录临时文件，
  同时流式计算 SHA-256，完成后原子 `rename`；中断、截断或校验失败不会留下目标文件或临时文件。
  - 可选校验：请求头 `X-Upload-SHA256: <hex>` 或 query `?sha256=<hex>`；不匹配返回 `400`。
  - 响应包含 `{ok, path, size, sha256, duration_ms}`。
- 下载：`/__download` 支持 HTTP `Range`（`206 Partial Content`、`Content-Range`、无效范围 `416`、`HEAD`）。
- 客户端 `client/wbexec.py --upload` 分块读取并计算校验和；`--download` 写入 `.part` 临时文件，
  网络中断后保留 `.part`，下次运行自动带 `Range` 续传，完成后原子替换（`--no-resume` 可强制重下）。

## 目录打包与任务产物（B4）

```bash
# 打包目录/文件（format: tar.gz 默认 / tar / tar.zst；省略 output 时写到 WB_PACKS_DIR）
curl -sS "$BASE/__pack" -H 'Content-Type: application/json' \
  -d '{"path":"/workspace/project","format":"tar.gz","output":"/workspace/out/project.tar.gz"}'
# => {"ok":true,"path":...,"format":...,"size":...,"sha256":...,"duration_ms":...}

# 异步任务声明产物目录（相对路径基于任务 cwd；也支持 {"path":"dist","name":"build"}）
curl -sS "$BASE/__jobs" -H 'Content-Type: application/json' \
  -d '{"cmd":"make build","cwd":"/workspace/project","artifacts":["dist"]}'
curl -sS "$BASE/__jobs/<id>"                         # artifacts: [{name,size,sha256}]
curl -sS "$BASE/__jobs/<id>/artifacts"               # 产物列表
curl -sS "$BASE/__jobs/<id>/artifacts/dist/app.js"   # 下载产物（支持 Range/HEAD）
```

- 打包调用系统 `tar`/`gzip`/`zstd`，写临时文件后原子替换；失败返回明确错误，不覆盖已有输出。
- 任务成功结束时把声明的文件/目录硬链接（不可用时复制）到 `$WB_JOBS_DIR/<id>/artifacts/` 并计算大小与 SHA-256；
  任务日志 `output.log` 与产物分开保存、互不覆盖。成功任务缺失的产物路径记录在 `artifact_errors`；失败任务不收集产物。
- `WB_ARTIFACT_RETENTION`（默认 20）限制保留产物的最近任务数；更旧任务的 `artifacts/` 会被清理，日志仍保留。

## 压缩命令协议（B5）

- `POST /__exec` 与 `POST /__jobs` 支持可选字段 `cmd_gzip_base64`（命令 UTF-8 → gzip → base64）；
  服务端直接解码执行，原始 `cmd` 字段继续兼容。解码失败、空命令、非 UTF-8 或解压后超过 1 MiB 返回 `400`。
- 能力探测：`GET /__capabilities`（以及 `/healthz` 的 `protocol_version: 2`、`capabilities` 列表）。
- `client/wbexec.py` 自动探测能力：新服务端使用 `cmd_gzip_base64`，旧服务端回退到 shell 包装的 `cmd`；
  可用 `WB_EXEC_PROTOCOL=legacy` 强制旧协议。

## 快照与导出（D1）

```bash
# 显式导出目录/文件（format: tar.gz 默认 / tar / tar.zst；tar.zst 需沙箱安装 zstd）
python client/wbexec.py --url "$LINK" --export /workspace/project --export /workspace/etc \
  --format tar.zst --output project.tar.zst
# 本地校验并解包
sha256sum -c project.tar.zst.sha256
tar --zstd -xf project.tar.zst
sha256sum -c .wb-export/SHA256SUMS
```

- `POST /__export`（别名 `/export`）接受 JSON `{paths: [...], format?, output?}`；仅导出显式列出的路径，要求非空、最多 32 项、去重且互不嵌套，拒绝文件系统根目录与 `.wb-export` 保留名，**不会默认扫描整个沙箱**。
- 归档顶层使用各源 basename；包内固定包含 `.wb-export/manifest.json`（schema 1、源列表、汇总、逐项类型/大小/SHA-256/权限/mtime）和 `.wb-export/SHA256SUMS`（覆盖所有普通文件，兼容 `sha256sum -c`）。
- 归档旁生成 `<archive>.manifest.json`（附加归档 `name`/`size`/`sha256`）与 `<archive>.sha256`（校验归档自身）。省略 `output` 时写入 `WB_PACKS_DIR`；目标或 sidecar 已存在返回 `409`，不覆盖。
- 不跟随目录内符号链接（按链接归档并记录 `link_target`），跳过特殊文件并记入 `skipped`；`WB_SNAPSHOT_TIMEOUT`（默认 600 秒）限制单次导出，超时返回 `504`，取消/失败清理临时文件与半成品。
- 导出只在沙箱本地生成文件，不自动上传到任何远端；需要远端同步用 D2 的 `/__sync`。
  导出大目录时可加 `--timeout 600`；客户端 HTTP 超时随 `--timeout` 增加，服务端另有 `WB_SNAPSHOT_TIMEOUT` 限制。

## 项目同步（D2）

```bash
# 把沙箱项目推到本地/挂载目录（默认不删除目标多余文件，先写暂存目录再原子替换）
python client/wbexec.py --url "$LINK" --sync /workspace/project --sync-to /mnt/nas/project

# 通过 rclone 推送到已配置的远端，或 s3:// 地址（认证由适配层生成临时 rclone 配置）
python client/wbexec.py --url "$LINK" --sync /workspace/project --sync-to myremote:project
python client/wbexec.py --url "$LINK" --sync /workspace/project --sync-to s3://bucket/project   --sync-exclude node_modules --sync-exclude '*.log'

# 从远端拉回项目；加 --sync-delete 使目标成为远端精确镜像，--sync-dry-run 只查看计划
python client/wbexec.py --url "$LINK" --sync /workspace/project --sync-from user@host:/srv/project   --sync-ssh-key ~/.ssh/id_ed25519 --sync-delete --sync-dry-run
```

- `POST /__sync`（别名 `/sync`）接受 JSON `{path, remote, direction?, tool?, delete?, dry_run?, exclude?, config?, ssh_key?, ssh_port?, auth?}`，只同步单个项目目录（`push` 默认沙箱 → 远端，`pull` 远端 → 沙箱）；`path` 默认基于 `WB_WORKDIR`。
- 不自己实现同步协议：底层调用系统 `rsync` 或 `rclone`（未安装返回 `501` 并提示）。缓存参数、进度与错误均做有界截断，返回结构化同步摘要 `{tool, direction, path, remote, delete, dry_run, summary:{files, created, deleted, transferred_files, total_bytes, transferred_bytes, literal_bytes, ...}, output, duration_ms}`。
- 远端地址适配：本地路径/绝对路径（rsync）、`user@host:path`/`ssh://user@host:port/path`（rsync over ssh，`BatchMode=yes`，`ssh_key`/`ssh_port`）、`host::module` 与 `rsync://`（认证用 `auth.password` → `RSYNC_PASSWORD`，不在 argv 中出现）、rclone 配置远端 `name:path`（可用 `--sync-config` 或 `WB_SYNC_RCLONE_CONFIG`）、`s3://bucket/prefix`、`gs://bucket/prefix`、`sftp://user@host:port/path`（URL 地址会生成 0600 临时 rclone 配置并自动清理，支持 `auth` 字段）。
- 失败不会破坏目标目录：`pull` 以及目标是沙箱本地路径的 `push` 先在目标同父目录的 `.wbsync-stage-*` 暂存（默认先复制目标现有内容以保留本地独有文件），成功后原子替换并对旧目录回滚保护；任意失败/超时/取消都会清理暂存目录。直接写远端时使用 rsync `--delay-updates`（配 `--delete-delay`）和 rclone 临时文件替换，默认不删除目标多余文件，`delete: true` 才镜像删除。
- `WB_SYNC_TIMEOUT`（默认 600 秒）限制单次同步，超时返回 `504`，客户端断开返回 `408`；`auth` 中的密码/密钥与 URL 凭证不会出现在响应或输出中。大目录同步可加 `--timeout 600`（客户端 HTTP 超时随 `--timeout` 增加，服务端另有 `WB_SYNC_TIMEOUT` 限制）。

## 服务清单（schema 2）

除了手写 `ROUTES_DIR/*.conf`，可以用 JSON 服务清单登记 HTTP 服务。清单路径由 `SERVICES_FILE` 配置，
默认 `$WB_STATE_DIR/services.json`（不存在时视为空清单）；修改后执行 `wbstack reload` 即可生效。
清单使用 schema 2，旧版 schema 1（单 `path`）不再支持；使用方仓库应先升级 `wb-connect` 再启用 schema 2 清单：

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

- 顶层必填 `schema: 2` 与 `services` 列表。每个服务必填 `name`（字母或数字开头，可含 `._-`）、
  `public_paths`（非空绝对路径数组）、`upstream`（`host:port`，可带 `http://`/`https://` 前缀）与
  `route`（`{"mode": "generated" | "manual"}`）。可选：`title`（默认 `name`）、`websocket`（默认 `false`）、
  `health`、`auth`。
- `route.mode = "generated"`：为 `public_paths` 中每个路径生成 `location <path>` 前缀代理，写入
  `$WB_STATE_DIR/rendered-services.d/<name>.conf`（含 `proxy_pass`、`Host`/`X-Forwarded-*`，`websocket: true`
  时透传 `Upgrade`/`Connection`）。`auth.hook` 生成 `auth_request`；若该钩子在 `EDGE_HOOKS_FILE` 中声明且
  没有手写同名 location，会自动生成 `rendered-services.d/_hooks.conf` 中的内部 location。生成型不支持根路径 `/`。
- `route.mode = "manual"`：只登记到 `$WB_STATE_DIR/services-index.json` 和工作台，适用于由手写
  `ROUTES_DIR/*.conf` 或 `ROOT_CONF_FILE` 提供路由的服务；不生成任何 nginx 文件、不生成 hook location，
  可以登记 `/`。`auth` 仅作为展示元数据，不参与渲染。
- `health` 目前支持 `{"type": "http", "url": "http://.../..."}`，仅作为元数据记录；真实探测留待后续阶段。
- 渲染前校验：JSON/字段/类型、`schema`、重复 `name`、重复 `public_paths`（忽略末尾 `/`，含单个服务内部重复）、
  非法 `route.mode`、生成型根路径、网关保留路径（`/healthz`、`/sw.js`、`/workbench`、`/_internal`、
  `/__*` 及控制面别名）以及手写路由/模板的重复 location。多个服务共享同一上游端口是允许的。
  错误信息包含清单来源、`services[i]` 与相关服务名；校验失败不会改动已渲染配置或运行中的 nginx。
- `services-index.json` 使用 schema 2，条目字段为
  `name/title/public_paths/upstream/websocket/health/auth/route_mode/generated_route`
  （`manual` 的 `generated_route` 为 `null`，`generated` 为 `rendered-services.d/<name>.conf`）。
- 配置哈希覆盖 nginx 实际加载的文件（含生成的 `rendered-services.d/*.conf`）；仅修改 `manual` 条目不会改变
  nginx 版本，但 `render`/`reload` 会更新 `services-index.json`。`nginx -t` 报错会映射回清单中的服务来源。

## 浏览器工作台（C2）

通过分享链接打开 `https://<SANDBOX_HOST>/workbench/` 即可使用轻量工作台（纯静态 HTML/CSS/JS，
由 nginx 直接提供 `edge/workbench/`，不需要本地开发服务器或外部 CDN）：

- **服务入口**：读取服务清单渲染出的 `services-index.json`，显示标题、公开路径列表、上游、路由模式
  （手写路由/清单生成）、WebSocket/鉴权/已登记的健康检查地址。
- **当前状态与配置版本**：显示 nginx、wbexec、edge-helper、workbench-api 的运行/健康状态、PID，以及
  sources/disk/effective 配置版本、`PENDING` 状态、日志总量、磁盘与系统信息。
- **异步任务与日志**：创建/列出/取消 `/__jobs` 任务；查看完整日志，或用 SSE 实时跟随（断线后按
  `offset` 续读），并下载任务产物。
- **文件上传与下载**：调用 `/__upload` 与 `/__download`；下载前会用 `HEAD` 探测，失败时显示后端错误信息。
- **资源与网络诊断**：按需调用 `wbstack diagnose`（可选跳过网络探测），展示每项检查的状态、耗时、摘要与原始 JSON。
- 设置 `WB_EXEC_TOKEN` 时，可在页面底部「控制面令牌」中填写，令牌只保存在当前标签页会话。

工作台后端是只监听回环的 `wbstack workbench-api`（默认 `127.0.0.1:3103`，由 `wbstack start` 作为
`workbench` 服务启动/停止并参与健康检查），复用现有 `probe_services` / `config_state` / `diagnose` JSON 结构：

| 路径 | 返回 |
| --- | --- |
| `GET /workbench/api/services` | `services-index.json` 内容（服务入口、清单来源、配置哈希） |
| `GET /workbench/api/health` | 与 `wbstack health` 相同的 JSON（服务/配置/日志/磁盘/系统） |
| `GET /workbench/api/config` | 与 `wbstack health` 中 `config` 相同的配置状态 |
| `GET /workbench/api/diagnostics?network=1&timeout=5` | 与 `wbstack diagnostics` 相同的 JSON；`network=0` 跳过网络探测，非法参数返回 `400` JSON 错误 |
| `GET /workbench/api/healthz` | workbench-api 自身健康检查 |

配置项 `WB_WORKBENCH_BIND`（默认 `127.0.0.1`）与 `WB_WORKBENCH_PORT`（默认 `3103`）。

## 配置版本与运行状态

- 每次渲染的配置集（`nginx.conf` + root conf + `rendered-routes.d/*.conf` + `rendered-services.d/*.conf`）
  带一个 SHA-256 版本号；
  nginx 通过 `/sw.js` 与 `/healthz` 响应头 `X-WB-Config` 报告**正在生效**的版本。
- `wbstack status` 同时显示 `sources`（当前源文件渲染结果）、`disk`（磁盘上的 `nginx.conf`）、
  `effective`（nginx 实际生效）三个版本号；修改配置但未 reload 时显示 `PENDING`。
- `WB_STATE_DIR/status.json` 记录配置路径/哈希、最近渲染时间、最近应用时间、最近 reload 结果与 PID
  （不含 token 或环境变量值）。

## 日志轮转与诊断

- 默认单个日志到 5 MiB 后按 rename 轮转，保留 3 个历史文件（`.1`…`.3`），由 `WB_LOG_MAX_BYTES` /
  `WB_LOG_KEEP` 调整；nginx、两个 Go 服务与 workbench-api 收到 `SIGUSR1` 后重开当前日志文件，进程重启后继续写当前日志。
- `wbstack status` / `health` 输出日志总大小与状态目录所在文件系统的剩余空间（`WB_DISK_MIN_FREE_MB`
  为告警阈值，默认 256 MiB）。
- `wbstack diagnostics` 输出结构化诊断 JSON：CPU/负载、内存/swap、磁盘与 inode、监听端口、
  nginx/wbexec/edge-helper/workbench-api 进程、路由里的业务上游 TCP 探测、DNS、HTTP/HTTPS 出站、EasyTier 地址。
  每项独立超时（`WB_DIAG_TIMEOUT`，默认 5s），单项失败不影响整体结果，也不输出环境变量值。
  `--no-network` 只跑本地检查，`--summary` 输出单行摘要。

## 接入业务路由

在配置里设置：

```ini
ROUTES_DIR=/workspace/workbuddy-exec/services/routes.d
EDGE_HOOKS_FILE=/workspace/workbuddy-exec/services/hooks.json
SERVICES_FILE=/workspace/etc/services.json
```

- 路由片段支持 `@@KEY@@` 占位符：配置中的任意 `KEY` 都会替换进 `ROUTES_DIR/*.conf`，渲染结果在 `$WB_STATE_DIR/rendered-routes.d/`。
  渲染前会检查重复 `location`、未知占位符、误用的 http 专用指令等，错误信息带源文件与行号。
- 钩子文件声明 `/_internal/*` 内部端点，由 edge-helper 实现 `cookie-login` 与 `json-header` 两种类型，字段说明见 `connect/README.md`。
- 业务路由的 nginx 配置中通过 `auth_request` 调用这些内部端点，并在需要时用 `auth_request_set` 取出上游响应头。

## 测试

```bash
cd connect && go test ./... && go vet ./...
python3 -m unittest discover -s tests -v      # wbstack 单元测试（跨平台）
# WSL 内
python3 tests/smoke_stack.py
```

冒烟测试覆盖：控制面 exec/upload/download、流式上传校验与 Range 下载、目录打包与任务产物、显式目录导出与清单/校验和、
压缩命令协议、
异步任务创建/查询/取消/失败/日志、`/sw.js`、钩子与令牌轮换、路由前缀剥离、WebSocket 升级头、未知路径 404、
`reload` 生效与失败保留旧配置、配置版本头、`PENDING` 状态、重复路由拒绝、日志轮转与重开、`diagnostics`，
以及服务清单生成路由/入口列表、与手写路由共存和清单校验报错，以及工作台静态页面与 `workbench-api`
（服务入口/状态/配置/诊断及错误路径）。客户端测试见 `tests/test_client.py`。

## 安全说明

- `/__exec` 可执行 shell 命令；默认依赖 WorkBuddy 分享网关鉴权，可设置 `WB_EXEC_TOKEN` 增加一层校验。
- 分享链接等价于沙箱 root 访问权限，不要公开传播。

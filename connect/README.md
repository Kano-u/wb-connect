# connect — Go 服务

本目录是独立的 Go 模块（Go 1.22+），包含两个静态二进制：

| 命令 | 作用 | 默认监听 |
| --- | --- | --- |
| `cmd/wbexec` | 通用控制面：`/__exec`、`/__jobs`、`/__upload`、`/__download`、`/__pack`、`/__export`、`/__sync`、`/__capabilities`、`/healthz`、状态 JSON | `WB_BIND:WB_PORT`（wbstack 下为 `127.0.0.1:3101`） |
| `cmd/edge-helper` | nginx `auth_request` 内部 helper：按 `EDGE_HOOKS_FILE` 执行可配置钩子 | `EDGE_BIND:EDGE_PORT`（默认 `127.0.0.1:3102`） |

两者都**不代理业务流量**；业务路由由应用仓库以 `ROUTES_DIR/*.conf` 提供，由 nginx 直接转发到上游。
数据面在 nginx，控制面与鉴权小逻辑在 Go。

## 目录

```text
connect/
├── go.mod
├── cmd/
│   ├── wbexec/main.go
│   └── edge-helper/main.go
├── internal/
│   ├── wbexec/
│   │   ├── config.go         环境变量解析
│   │   ├── server.go         HTTP 路由与处理器
│   │   ├── exec.go           命令执行、输出截断
│   │   ├── process_unix.go   进程组与超时清理（Unix）
│   │   ├── process_other.go  非 Unix 回退
│   │   └── util.go
│   ├── edge/
│   │   ├── config.go         钩子配置加载与 cookie 名计算
│   │   ├── server.go         auth_request 子请求与钩子实现
│   │   └── server_test.go
│   └── logfile/              可重开日志 sink（SIGUSR1 重开，供日志轮转）
└── bin/                      构建产物（Linux/amd64 静态二进制）
```

## 构建

```bash
# 在 wb-connect 仓库根目录执行；默认 linux/amd64、CGO_ENABLED=0、-trimpath -s -w
bash scripts/build-go.sh

# 自定义平台
GOOS=linux GOARCH=arm64 bash scripts/build-go.sh

# 或直接使用 Go
cd connect
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o bin/wbexec ./cmd/wbexec
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o bin/edge-helper ./cmd/edge-helper
```

## 测试

```bash
cd connect
gofmt -l .
go vet ./...
go test ./...

# 完整链路（真实 nginx + 真实二进制 + mock 应用）在仓库根目录运行
python3 tests/smoke_stack.py
```

## wbexec（控制面）

### 环境变量

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `WB_BIND` | `0.0.0.0` | 监听地址 |
| `WB_PORT` | `3000` | 监听端口；wbstack 启动时传 `WB_CONTROL_PORT`（3101） |
| `WB_WORKDIR` | `/workspace` 或当前目录 | 默认工作目录，必须存在且为目录 |
| `WB_SHELL` | 自动探测 `bash`/`sh` | 用 `<shell> -lc <cmd>` 执行命令 |
| `WB_TIMEOUT` | `120` | 默认超时（秒） |
| `WB_MAX_TIMEOUT` | `600` | 请求可指定的最大超时（秒） |
| `WB_MAX_OUTPUT` | `262144` | stdout/stderr 每路最大返回字节数 |
| `WB_MAX_BODY` | `1048576` | 请求体上限（`/__exec` JSON） |
| `WB_MAX_UPLOAD` | `67108864` | `/__upload` 单文件上限（默认 64 MiB） |
| `WB_JOBS_DIR` | `$WB_STATE_DIR/jobs` 或 `<workdir>/.wbexec-jobs` | 异步任务目录：每个任务一个子目录，含 `meta.json` 与 `output.log` |
| `WB_MAX_JOBS` | `4` | 同时运行的异步任务数，超出进入 `queued` |
| `WB_JOB_TIMEOUT` | `3600` | 异步任务默认超时（秒） |
| `WB_JOB_MAX_TIMEOUT` | `86400` | 异步任务允许指定的最大超时（秒） |
| `WB_JOB_RETENTION` | `100` | 保留的已结束任务数量（按创建时间清理最旧的，含其目录） |
| `WB_ARTIFACT_RETENTION` | `20` | 保留任务产物目录（`<job>/artifacts/`）的最近任务数；更旧任务的产物清理但日志保留 |
| `WB_PACKS_DIR` | `$WB_STATE_DIR/packs`（即 `JobsDir` 同级 `packs`） | `/__pack` 与 `/__export` 未指定 `output` 时的默认输出目录 |
| `WB_SNAPSHOT_TIMEOUT` | `600` | 单次 `/__export` 超时（秒），超时返回 `504` 并清理临时文件 |
| `WB_SYNC_TIMEOUT` | `600` | 单次 `/__sync` 超时（秒），超时返回 `504` 并清理暂存目录 |
| `WB_SYNC_RCLONE_CONFIG` | 空 | 可选；rclone 配置文件默认路径（请求 `config` 可覆盖；URL scheme 生成的临时配置优先） |
| `WB_EXEC_TOKEN` | 空 | 非空时要求 `X-Exec-Token` 请求头（同样适用于 `/__jobs*`） |
| `WB_LOG_FILE` | 空 | 非空时日志追加写入该文件（wbstack 设为 `<state>/wbexec.log`），收到 `SIGUSR1` 后重开（日志轮转） |

### 路由

| 方法与路径 | 说明 |
| --- | --- |
| `GET /`、`GET /healthz` | 状态 JSON；`/healthz` 含 uptime、限制值、`protocol_version`、`capabilities` |
| `GET /__capabilities`、`GET /capabilities` | 能力探测：`{ok, service, version, protocol_version: 2, capabilities: [...]}` |
| `POST /__exec`、`POST /exec` | JSON `{cmd?, cmd_gzip_base64?, cwd?, timeout?, env?}` → `{ok, exit_code, stdout, stderr, timed_out, truncated, cwd, duration_ms}` |
| `POST /__upload`、`POST /upload` | 请求体为文件原始字节，`?path=<remote>`；流式写临时文件 + 可选 SHA-256 校验（`X-Upload-SHA256` 或 `?sha256=`）+ 原子替换 |
| `GET /__download`、`GET /download` | `?path=<remote>`，流式返回文件；支持 `HEAD`、`Range`（206/416） |
| `POST /__pack`、`POST /pack` | JSON `{path, format?, output?}` 调用系统 `tar`/`gzip`/`zstd` 打包目录或文件；临时文件 + 原子替换，返回 `size`/`sha256` |
| `POST /__export`、`POST /export` | JSON `{paths: [...], format?, output?}` 显式导出目录/文件；归档内嵌清单与逐文件校验和，生成 `.manifest.json` / `.sha256` sidecar |
| `POST /__sync`、`POST /sync` | JSON `{path, remote, direction?, tool?, delete?, dry_run?, exclude?, config?, ssh_key?, ssh_port?, auth?}` 用系统 `rsync`/`rclone` 同步单个项目目录，返回结构化摘要 |
| `POST /__jobs`、`POST /jobs` | JSON `{cmd?, cmd_gzip_base64?, cwd?, timeout?, env?, artifacts?}` → 立即返回 `{ok, id, status: "queued"}` |
| `GET /__jobs`、`GET /jobs` | `{ok, jobs, count}`，按创建时间倒序；不返回 `env` |
| `GET /__jobs/<id>` | 任务详情（状态、退出码、起止时间、cwd、输出路径、`artifacts`、`artifact_errors` 等）；不返回 `env` |
| `GET /__jobs/<id>/logs` | `text/plain`，完整合并日志（stdout+stderr），支持 `HEAD`/Range；`?follow=1` 切换为 SSE 实时日志 |
| `POST /__jobs/<id>/cancel` | 取消 `queued` 或 `running` 任务；运行中会杀掉整个进程组并等待收尾 |
| `GET /__jobs/<id>/artifacts` | `{ok, id, artifacts: [{name, size, sha256}]}` |
| `GET /__jobs/<id>/artifacts/<name>` | 下载任务产物（支持 `HEAD`/Range），`<name>` 可包含目录层级 |

实现要点：

- 命令在独立进程组运行；超时用 `SIGKILL` 杀整个进程组，返回 `exit_code: 124`、`timed_out: true`。
- stdout/stderr 落到临时文件后按上限读取，避免内存无界增长。
- 异步任务复用同一套进程组/超时清理逻辑；状态为 `queued`、`running`、`succeeded`、`failed`、
  `timed_out`、`cancelled`、`unknown`。`meta.json` 用临时文件 + rename 原子写入。
- 任务输出完整写入 `<WB_JOBS_DIR>/<id>/output.log`，不受 `WB_MAX_OUTPUT` 截断限制；请求的 `env`
  不写入元数据，也不会出现在列表/详情响应中。
- 服务重启后已完成任务的元数据和日志仍可读取；启动时发现遗留的 `queued`/`running` 任务会改为
  `unknown`（带 `finished_at` 与错误说明），不会假装恢复执行。正常关闭会取消排队任务并终止运行中任务的进程组。
- `/__jobs/<id>/logs?follow=1` 返回 `text/event-stream`：默认从偏移 0 开始，按字节偏移增量读取 `output.log`，
  每 100ms 检查新数据，空闲 15s 发送 SSE 注释心跳，单次写超时 30s。事件 `id` 是已发送到的字节偏移，
  可用 `?offset=N` 或 `Last-Event-ID: N` 续读；任务结束时发完剩余日志后发送 `event: end`
  （JSON 含 `status`、`exit_code`、`timed_out`、`offset`、`finished_at`）并关闭连接。已完成任务也走同一套文件回放。
- 慢客户端或断开连接只影响该 SSE handler（写超时后退出），任务进程与日志文件不受影响；日志始终完整落盘。
- 路径经 `filepath.Abs` 解析；相对路径基于 `Workdir`。当前**不做沙箱/jail 限制**（服务本身即远程 shell）。
- `/__download` 用 `http.ServeContent` 流式发送并设置 `Content-Disposition`，支持 Range/HEAD。
- 上传在目标同目录创建临时文件，按块流式写入并计算 SHA-256；写完校验后 `rename` 原子替换；请求缺 `Content-Length`、截断、超限或校验失败返回 4xx/413，且不留下目标或临时文件。
- `cmd_gzip_base64` 与 `cmd` 二选一；同时存在时优先压缩字段。解码/decompress 失败返回 400 并指明字段。
- 任务 `artifacts` 接受路径字符串或 `{path, name}` 对象（最多 32 项、名称不可重复且不能包含路径分隔符）；
  成功任务结束时复制/硬链接到 `<jobDir>/artifacts/` 并计算大小与 SHA-256（失败任务不收集产物）。
  `WB_ARTIFACT_RETENTION` 清理较旧任务的产物目录。
- `/__export` 只处理显式 `paths`（非空、最多 32 项、去重、禁止嵌套/重叠与文件系统根目录，拒绝 `.wb-export`
  保留与重复 basename），不扫描 `Workdir`。归档由 Go `archive/tar` 流式写出（`tar.gz` 用 `compress/gzip`，
  `tar.zst` 通过管道调用系统 `zstd`），逐文件边写边算 SHA-256；包内 `.wb-export/manifest.json` 记录源列表、
  汇总与条目（类型/大小/哈希/权限/mtime/link_target），`.wb-export/SHA256SUMS` 供本地 `sha256sum -c`。
  归档旁原子写入 `<archive>.manifest.json`（含归档自身 `name`/`size`/`sha256`）与 `<archive>.sha256`；
  输出或 sidecar 已存在返回 `409`，失败/取消/超时（`WB_SNAPSHOT_TIMEOUT`，默认 600s，超时 `504`）清理临时文件。
- `/__sync` 只处理单个项目目录；底层调用系统 `rsync` 或 `rclone`（缺失返回 `501`），默认不删除目标多余文件，
  `delete: true` 才镜像删除。`pull` 及目标是本地路径的 `push` 先写入目标同父目录的 `.wbsync-stage-*`（默认先复制
  目标现有内容），成功后再原子替换并回滚保护，失败/超时/取消清理暂存目录；直接写远端使用 rsync
  `--delay-updates`/`--delete-delay`。地址适配支持本地路径、`user@host:path`/`ssh://`（`BatchMode=yes`、
  `ssh_key`/`ssh_port`）、`host::module`/`rsync://`（`auth.password` → `RSYNC_PASSWORD`）、rclone `name:path`
  （`config`/`WB_SYNC_RCLONE_CONFIG`）、`s3://`/`gs://`/`sftp://`（生成 0600 临时 rclone 配置并清理）；响应与输出
  会脱敏密码/密钥/URL 凭证。摘要解析 rsync `--stats` 与 rclone stats 行。
- 日志默认写 `stderr`；`WB_LOG_FILE` 非空（wbstack 启动时设置）时追加写入该文件，收到 `SIGUSR1` 后重开文件
  （`internal/logfile`）。wbstack 按 rename 轮转后发送该信号，进程重启后继续写当前日志。

## edge-helper（可配置钩子）

只监听回环，供 nginx `auth_request` 调用。不包含应用名；所有应用相关路径、文件名、Cookie 前缀都在
`EDGE_HOOKS_FILE`（JSON）里声明。

### 环境变量

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `EDGE_BIND` | `127.0.0.1` | 监听地址 |
| `EDGE_PORT` | `3102` | 监听端口 |
| `EDGE_HOOKS_FILE` | `<state>/hooks.json` | 钩子配置文件 |
| `EDGE_PUBLIC_HOST` | 取 `SANDBOX_HOST` | 计算 cookie 名时的默认主机名（也可在钩子里用 `cookie_host` 覆盖） |
| `EDGE_LOG_FILE` | 空 | 非空时日志追加写入该文件（wbstack 设为 `<state>/edge.log`），收到 `SIGUSR1` 后重开（日志轮转） |

### 钩子配置

```json
{
  "hooks": {
    "/_internal/app-auth": {
      "type": "cookie-login",
      "token_file": "/path/to/web.token",
      "cookie_prefix": "app-auth-",
      "login_path": "/app/",
      "token_param": "token",
      "login_header": "X-Login-Location",
      "redirect_status": 401,
      "missing_status": 503,
      "cookie_host": ""
    },
    "/_internal/app-key": {
      "type": "json-header",
      "source_file": "/path/to/config.json",
      "json_field": "api_key",
      "override_env": "APP_API_KEY",
      "header": "X-App-Key",
      "value_prefix": ""
    }
  }
}
```

默认值：`token_param=token`、`login_path=/`、`login_header=X-Login-Location`、
`redirect_status=401`、`missing_status=503`；`cookie_host` 缺省时依次取 `EDGE_PUBLIC_HOST`、`SANDBOX_HOST`、`127.0.0.1`。
`cookie-login` 的 cookie 名为 `cookie_prefix + base64url(sha256(lowercase(hostOnly(cookie_host))))`（去掉末尾 `=`）。

### 子请求

| 路径 | 结果 |
| --- | --- |
| `GET /healthz` | `200` + 服务状态 JSON（含已加载钩子路径） |
| `cookie-login` 路径 | 已带有效 cookie 或 `?token=` → `204`；否则 `401` + `<login_header>: <login_path>?token=<token>`；token 文件缺失 `503` |
| `json-header` 路径 | `204` + `<header>: <value_prefix><value>`（值缺失或非 latin-1 时不带该头） |

实现要点：

- `X-Original-URI` 里的查询参数按原顺序保留；`cookie-login` 只跳过已有 `token` 参数再追加当前 token。
- token 文件 / JSON 文件按 `mtime+size` 缓存，文件变化后自动重读，**轮换无需重启或 reload**。
- 文件读取失败不会让 helper 崩溃：`cookie-login` 返回明确 `503`，`json-header` 返回 `204` 但不带注入头。
- 所有响应带 `Cache-Control: no-store`。
- 日志默认写 `stderr`；`EDGE_LOG_FILE` 非空时写入该文件，收到 `SIGUSR1` 后重开（日志轮转）。

## nginx 协作与扩展

nginx 基础模板在 `../edge/nginx.conf.tmpl`，只包含通用控制面路由和 `include ROUTES_DIR/*.conf`。
应用路由片段由使用方仓库提供，常用写法：

```nginx
# 自动登录（cookie-login 钩子）
location = /_internal/app-auth {
    internal;
    proxy_pass http://edge_helper_upstream/_internal/app-auth;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_pass_request_body off;
    proxy_set_header Content-Length "";
    proxy_set_header Host $host;
    proxy_set_header X-Original-URI $request_uri;
}

location /app/ {
    auth_request /_internal/app-auth;
    auth_request_set $app_login $upstream_http_x_login_location;
    error_page 401 = @app_login;
    proxy_pass http://127.0.0.1:3080/;
    proxy_set_header Host @@SANDBOX_HOST@@;
}

location @app_login {
    add_header Cache-Control "no-store" always;
    return 302 $app_login;
}
```

```nginx
# key 注入（json-header 钩子）
location = /_internal/app-key {
    internal;
    proxy_pass http://edge_helper_upstream/_internal/app-key;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_pass_request_body off;
    proxy_set_header Content-Length "";
    proxy_set_header Host $host;
}

location /v1/ {
    auth_request /_internal/app-key;
    auth_request_set $app_key $upstream_http_x_app_key;
    proxy_pass http://127.0.0.1:7863;
    proxy_set_header Authorization "Bearer $app_key";
}
```

新增服务时：

1. 在应用仓库写 `ROUTES_DIR/<name>.conf`（上游地址、Host 重写、超时/流式/WS 设置）；
2. 需要动态 secret 或自动登录时，在应用仓库的 `EDGE_HOOKS_FILE` 里声明钩子，并在路由里 `auth_request`；
3. 不要在本目录实现流式代理；那属于 nginx；
4. 修改后跑 `go test ./...`、`scripts/build-go.sh` 和 `tests/smoke_stack.py`。

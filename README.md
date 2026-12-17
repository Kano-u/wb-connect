# wb-connect

WorkBuddy 云端沙箱的**通用网络接入层**：一个 nginx 数据面 + 两个 Go 服务 + 一个 Python 启动器。
与具体业务解耦；业务仓库（如 `workbuddy-exec`）只通过 `routes.d/*.conf` 与 `hooks.json` 注入自己的路由和鉴权钩子。

## 组成

```text
公网 :3000
  ▼ nginx（唯一公网端口，按配置渲染 routes.d）
  ├─ 控制面 /__exec、/__upload、/__download、/healthz → Go wbexec :3101
  ├─ /sw.js → 自销毁 Service Worker
  ├─ /_internal/<hook> → Go edge-helper :3102（cookie-login / json-header 钩子）
  └─ 业务路由（ROUTES_DIR/*.conf，占位符 @@KEY@@ 从 wb.env 渲染）
```

| 路径 | 作用 |
| --- | --- |
| `bin/wbstack` | 渲染 nginx 配置 + 路由片段、启动/看护 nginx/wbexec/edge-helper（start/stop/restart/status/check/render/logs） |
| `connect/` | Go 模块 `connect`：`cmd/wbexec`、`cmd/edge-helper`、`internal/wbexec`、`internal/edge` |
| `edge/` | `nginx.conf.tmpl`、`sw.js` 模板 |
| `client/wbexec.py` | 控制接口本地客户端（执行/上传/下载） |
| `scripts/build-go.sh` | 构建 Go 二进制到 `connect/bin/` |
| `scripts/bootstrap.sh` | 通用首次部署：安装 nginx、写配置、构建、启动 |
| `tests/smoke_stack.py` | WSL/Linux 冒烟测试（真实起 nginx + 双 Go 服务） |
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

# 管理
python3 bin/wbstack --config /workspace/etc/wb.env status
python3 bin/wbstack --config /workspace/etc/wb.env check
python3 bin/wbstack --config /workspace/etc/wb.env render
python3 bin/wbstack --config /workspace/etc/wb.env restart
```

WorkBuddy 部署后在拿到分享链接前可能还不知道 `SANDBOX_HOST`，`bootstrap.sh` 会先用 `localhost` 生成配置；
拿到真实域名后修改 `/workspace/etc/wb.env` 的 `SANDBOX_HOST` 并执行 `wbstack restart` 即可。

## 接入业务路由

在配置里设置：

```ini
ROUTES_DIR=/workspace/workbuddy-exec/services/routes.d
EDGE_HOOKS_FILE=/workspace/workbuddy-exec/services/hooks.json
```

- 路由片段支持 `@@KEY@@` 占位符：配置中的任意 `KEY` 都会替换进 `ROUTES_DIR/*.conf`，渲染结果在 `$WB_STATE_DIR/rendered-routes.d/`。
- 钩子文件声明 `/_internal/*` 内部端点，由 edge-helper 实现 `cookie-login` 与 `json-header` 两种类型，字段说明见 `connect/README.md`。
- 业务路由的 nginx 配置中通过 `auth_request` 调用这些内部端点，并在需要时用 `auth_request_set` 取出上游响应头。

## 测试

```bash
cd connect && go test ./... && go vet ./...
# WSL 内
python3 tests/smoke_stack.py
```

## 安全说明

- `/__exec` 可执行 shell 命令；默认依赖 WorkBuddy 分享网关鉴权，可设置 `WB_EXEC_TOKEN` 增加一层校验。
- 分享链接等价于沙箱 root 访问权限，不要公开传播。

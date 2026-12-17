# AGENTS.md

本仓库是 **wb-connect**：WorkBuddy 云端沙箱的通用网络接入层（nginx 数据面 + Go `wbexec` 控制面 + Go `edge-helper` 钩子引擎 + `wbstack` 管理器）。
业务仓库（如 `workbuddy-exec`）通过 `ROUTES_DIR` 与 `EDGE_HOOKS_FILE` 注入路由和鉴权钩子，本仓库不写死具体业务。

## 用户需求与部署约定

- 入口优先级：**WorkBuddy 分享链接直连 > EasyTier 虚拟网 > 隧道/自定义域名（默认不用）**。
- 本仓库作为**单独的应用**，会由用户在 WorkBuddy 中直接部署 `wb-connect` 项目，然后交给 agent 分享链接。
  - WorkBuddy 部署启动命令使用 `bash scripts/boot.sh`（前台看护循环）；也可先手动 `bash scripts/bootstrap.sh`。
  - 首次启动允许 `SANDBOX_HOST` 未设置（默认 `localhost`）；拿到真实分享链接后，再把 `/workspace/etc/wb.env` 的 `SANDBOX_HOST` 改成真实域名并 `wbstack restart`。
  - 部署后用户会提供分享链接；agent 应先用链接验证 `/healthz`，再按需配置业务路由（`workbuddy-exec/services/routes.d`、`hooks.json`）。
- 公网只暴露 nginx 的 3000 端口；wbexec（3101）与 edge-helper（3102）只监听 `127.0.0.1`。

## 开发约束

- Go 模块位于 `connect/`（不是仓库根目录）；测试用 `cd connect && go test ./... && go vet ./...`。
- 修改后至少验证 `bash -n scripts/*.sh`、`bin/wbstack render/check`、WSL 下 `python3 tests/smoke_stack.py`。
- Linux 二进制在 `connect/bin/`；`scripts/build-go.sh` 构建 Linux/amd64，Go 不存在时复用已有二进制。
- 真实域名、分享码、密钥只放 `.state/` 或 `/workspace/etc/wb.env`，不提交。

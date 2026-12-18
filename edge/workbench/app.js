(() => {
  "use strict";

  const $ = (id) => document.getElementById(id);

  const state = {
    token: sessionStorage.getItem("wb-exec-token") || "",
    services: [],
    health: null,
    jobs: [],
    selectedJob: null,
    logAbort: null,
  };

  function setError(id, message) {
    const el = $(id);
    if (!el) return;
    el.textContent = message || "";
    el.hidden = !message;
  }

  function formatBytes(value) {
    if (value === null || value === undefined || Number.isNaN(Number(value))) return "-";
    let n = Number(value);
    const units = ["B", "KiB", "MiB", "GiB", "TiB"];
    let i = 0;
    while (n >= 1024 && i < units.length - 1) {
      n /= 1024;
      i += 1;
    }
    return i === 0 ? `${Math.round(n)} B` : `${n.toFixed(1)} ${units[i]}`;
  }

  async function responseError(resp) {
    let message = `${resp.status} ${resp.statusText || "请求失败"}`;
    const ct = (resp.headers.get("content-type") || "").toLowerCase();
    if (ct.includes("application/json")) {
      try {
        const data = await resp.json();
        if (data && data.error) message = data.error;
      } catch (_) {
        /* ignore malformed error body */
      }
    } else {
      try {
        const text = (await resp.text()).trim();
        if (text && text.length < 300) message = text;
      } catch (_) {
        /* ignore */
      }
    }
    return message;
  }

  async function request(path, options = {}, { control = false } = {}) {
    const headers = new Headers(options.headers || {});
    if (control && state.token) headers.set("X-Exec-Token", state.token);
    const resp = await fetch(path, { cache: "no-store", ...options, headers });
    if (!resp.ok) {
      const err = new Error(await responseError(resp));
      err.status = resp.status;
      throw err;
    }
    const ct = (resp.headers.get("content-type") || "").toLowerCase();
    let data = null;
    if (ct.includes("application/json")) {
      data = await resp.json();
    }
    return { resp, data };
  }

  function badge(text, cls) {
    const span = document.createElement("span");
    span.className = `badge ${cls || ""}`.trim();
    span.textContent = text;
    return span;
  }

  function statusClass(status) {
    if (status === "ok" || status === "succeeded" || status === "running") return "ok";
    if (status === "queued" || status === "skipped" || status === "unknown") return "warn";
    if (status === "failed" || status === "timed_out" || status === "cancelled" || status === "fail") return "bad";
    return "";
  }

  // -----------------------------------------------------------------------
  // Overview / health / config version
  // -----------------------------------------------------------------------

  async function loadHealth() {
    setError("overview-error", "");
    try {
      const { data } = await request("/workbench/api/health");
      state.health = data;
      renderHealth(data);
    } catch (err) {
      setError("overview-error", `加载状态失败：${err.message}`);
    }
    try {
      const resp = await fetch("/healthz", { cache: "no-store" });
      const configHeader = resp.headers.get("X-WB-Config") || "";
      if (configHeader) {
        state.effectiveHeader = configHeader;
        const badgeEl = $("config-badge");
        badgeEl.textContent = `生效配置 ${configHeader.slice(0, 12)}`;
        badgeEl.className = "badge accent";
        if (state.health) renderHealth(state.health);
      }
    } catch (_) {
      /* health API error is already shown above */
    }
  }

  function renderHealth(health) {
    const servicesBox = $("stack-services");
    servicesBox.innerHTML = "";
    const services = health.services || {};
    const labels = { nginx: "nginx", wbexec: "wbexec", edge: "edge-helper", workbench: "workbench-api" };
    for (const name of ["nginx", "wbexec", "edge", "workbench"]) {
      const info = services[name];
      if (!info) continue;
      const card = document.createElement("article");
      card.className = "card";
      const top = document.createElement("div");
      top.className = "card-top";
      const title = document.createElement("span");
      title.className = "card-title";
      const dot = document.createElement("span");
      dot.className = `dot ${info.running && info.health === "ok" ? "ok" : "bad"}`;
      title.appendChild(dot);
      title.appendChild(document.createTextNode(labels[name] || name));
      top.appendChild(title);
      top.appendChild(badge(info.running ? (info.health || "running") : "stopped",
        info.running && info.health === "ok" ? "ok" : "bad"));
      const meta = document.createElement("div");
      meta.className = "card-meta";
      meta.textContent = info.running ? `pid=${info.pid ?? "-"}  ${info.url || ""}` : "未运行";
      card.appendChild(top);
      card.appendChild(meta);
      servicesBox.appendChild(card);
    }

    const config = health.config || {};
    const configBox = $("config-summary");
    configBox.innerHTML = "";
    const row = (key, value, badgeNode) => {
      const div = document.createElement("div");
      div.className = "kv-row";
      const k = document.createElement("span");
      k.className = "kv-key";
      k.textContent = key;
      div.appendChild(k);
      if (badgeNode) div.appendChild(badgeNode);
      if (value !== undefined && value !== null && value !== "") {
        const v = document.createElement("span");
        v.className = "kv-val";
        v.textContent = String(value);
        div.appendChild(v);
      }
      configBox.appendChild(div);
    };

    row("配置来源版本", config.hash_sources || "（未渲染）");
    row("磁盘配置版本", config.hash_disk || "（无）");
    row("nginx 生效版本", config.hash_effective || "（未运行或不可达）");
    let configStateText = "正常";
    let configStateCls = "ok";
    if (config.error) {
      configStateText = `错误：${config.error}`;
      configStateCls = "bad";
    } else if (!config.nginx_running) {
      configStateText = "nginx 未运行";
      configStateCls = "warn";
    } else if (config.pending_reload) {
      configStateText = "PENDING：需要 wbstack reload";
      configStateCls = "warn";
    } else if (!config.sources_match_disk) {
      configStateText = "磁盘配置与来源不一致：需要 wbstack render";
      configStateCls = "warn";
    }
    row("配置状态", "", badge(configStateText, configStateCls));
    row("渲染/应用时间", `${config.rendered_at || "-"} / ${config.applied_at || "-"}`);

    const reload = config.reload || {};
    if (reload.last_at) {
      row("最近 reload", `${reload.last_ok ? "成功" : "失败"} ${reload.last_at}`
        + (reload.last_duration_ms != null ? ` (${reload.last_duration_ms} ms)` : "")
        + (reload.last_error ? ` — ${reload.last_error}` : ""));
    }

    if (state.effectiveHeader && state.health && state.effectiveHeader !== config.hash_sources) {
      row("公网响应头版本", state.effectiveHeader);
    }

    const badgeEl = $("config-badge");
    if (config.hash_effective) {
      badgeEl.textContent = `生效配置 ${config.hash_effective.slice(0, 12)}`;
      badgeEl.className = `badge ${config.pending_reload || config.error ? "warn" : "accent"}`;
    } else if (config.hash_disk) {
      badgeEl.textContent = `配置 ${config.hash_disk.slice(0, 12)}`;
      badgeEl.className = "badge warn";
    }

    const disk = health.disk || {};
    const fsList = (disk.filesystems || []).map((fs) =>
      `${fs.role || "?"} 剩余 ${formatBytes(fs.free_bytes)} / ${formatBytes(fs.total_bytes)}`).join("；");
    if (fsList) row("磁盘空间", fsList, disk.ok === false ? badge("不足", "bad") : null);
    const logs = health.logs || {};
    if (logs.total_bytes != null) {
      row("日志总量", `${formatBytes(logs.total_bytes)}（上限约 ${formatBytes(logs.limit_bytes)}，保留 ${logs.keep} 份）`);
    }
    const system = health.system || {};
    if (system.cores != null) {
      const load = (system.loadavg || []).join(" / ");
      const mem = system.mem_total_bytes != null
        ? `；内存 ${formatBytes(system.mem_available_bytes)} 可用 / ${formatBytes(system.mem_total_bytes)}`
        : "";
      row("系统", `${system.cores} 核${load ? "，负载 " + load : ""}${mem}`);
    }
    const meta = $("overview-meta");
    meta.textContent = health.generated_at ? `更新于 ${health.generated_at}` : "";
  }

  // -----------------------------------------------------------------------
  // Services
  // -----------------------------------------------------------------------

  async function loadServices() {
    setError("services-error", "");
    try {
      const { data } = await request("/workbench/api/services");
      state.services = Array.isArray(data.services) ? data.services : [];
      renderServices(data);
    } catch (err) {
      state.services = [];
      renderServices({ services: [] });
      setError("services-error", `加载服务列表失败：${err.message}`);
    }
  }

  function renderServices(index) {
    const list = $("service-list");
    list.innerHTML = "";
    $("services-empty").hidden = state.services.length > 0;
    for (const svc of state.services) {
      const card = document.createElement("article");
      card.className = "service-card";

      const paths = Array.isArray(svc.public_paths) ? svc.public_paths : [];
      const link = document.createElement("a");
      link.className = "service-link";
      link.href = paths[0] || "#";
      link.target = "_blank";
      link.rel = "noopener";
      link.textContent = svc.title || svc.name;
      card.appendChild(link);

      const meta = document.createElement("div");
      meta.className = "service-meta";
      meta.textContent = `${svc.name} · ${paths.join(", ") || "-"} → ${svc.upstream}`;
      card.appendChild(meta);

      const badges = document.createElement("div");
      badges.className = "badges";
      badges.appendChild(badge(
        svc.route_mode === "manual" ? "手写路由" : "清单生成",
        svc.route_mode === "manual" ? "" : "accent",
      ));
      if (svc.websocket) badges.appendChild(badge("WebSocket", "accent"));
      if (svc.auth && svc.auth.hook) badges.appendChild(badge(`鉴权 ${svc.auth.hook}`, ""));
      if (svc.health) badges.appendChild(badge("已登记健康检查地址", "ok"));
      else badges.appendChild(badge("未登记健康检查", ""));
      card.appendChild(badges);
      list.appendChild(card);
    }
    const meta = $("services-source");
    if (meta) meta.textContent = index.source || "";
  }

  // -----------------------------------------------------------------------
  // Jobs and logs
  // -----------------------------------------------------------------------

  async function loadJobs({ silent = false } = {}) {
    if (!silent) setError("jobs-error", "");
    try {
      const { data } = await request("/__jobs", {}, { control: true });
      state.jobs = Array.isArray(data.jobs) ? data.jobs : [];
      renderJobs();
    } catch (err) {
      if (!silent) setError("jobs-error", `加载任务失败：${err.message}`);
    }
  }

  function smallButton(label, cls, onClick) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = `btn small ${cls || ""}`.trim();
    btn.textContent = label;
    btn.addEventListener("click", onClick);
    return btn;
  }

  function renderJobs() {
    const body = $("jobs-body");
    body.innerHTML = "";
    $("jobs-empty").hidden = state.jobs.length > 0;
    for (const job of state.jobs) {
      const tr = document.createElement("tr");

      const idCell = document.createElement("td");
      idCell.className = "mono";
      idCell.textContent = job.id;
      tr.appendChild(idCell);

      const cmdCell = document.createElement("td");
      cmdCell.className = "cmd-cell";
      cmdCell.textContent = job.cmd || "";
      cmdCell.title = job.cwd ? `cwd: ${job.cwd}` : "";
      tr.appendChild(cmdCell);

      const statusCell = document.createElement("td");
      statusCell.appendChild(badge(job.status || "unknown", statusClass(job.status)));
      tr.appendChild(statusCell);

      const exitCell = document.createElement("td");
      exitCell.className = "mono";
      exitCell.textContent = job.exit_code === null || job.exit_code === undefined ? "-" : String(job.exit_code);
      tr.appendChild(exitCell);

      const timeCell = document.createElement("td");
      timeCell.className = "mono";
      timeCell.textContent = job.created_at || "-";
      tr.appendChild(timeCell);

      const actionCell = document.createElement("td");
      const actions = document.createElement("div");
      actions.className = "row-actions";
      actions.appendChild(smallButton("日志", "", () => showJobLogs(job.id, false)));
      actions.appendChild(smallButton("跟随", "", () => showJobLogs(job.id, true)));
      if (job.status === "queued" || job.status === "running") {
        actions.appendChild(smallButton("取消", "bad", () => cancelJob(job.id)));
      }
      for (const artifact of job.artifacts || []) {
        const link = document.createElement("button");
        link.type = "button";
        link.className = "link-btn";
        link.textContent = `产物 ${artifact.name}`;
        link.title = `${formatBytes(artifact.size)} sha256=${artifact.sha256}`;
        link.addEventListener("click", async () => {
          setError("jobs-error", "");
          try {
            const encoded = artifact.name.split("/").map(encodeURIComponent).join("/");
            const url = `/__jobs/${encodeURIComponent(job.id)}/artifacts/${encoded}`;
            const size = await downloadFromUrl(url, artifact.name.split("/").pop());
            $("job-msg").textContent = `已开始下载产物 ${artifact.name}${size ? "（" + formatBytes(size) + "）" : ""}`;
          } catch (err) {
            setError("jobs-error", `下载产物失败：${err.message}`);
          }
        });
        actions.appendChild(link);
      }
      actionCell.appendChild(actions);
      tr.appendChild(actionCell);
      body.appendChild(tr);
    }
  }

  async function createJob(event) {
    event.preventDefault();
    setError("jobs-error", "");
    $("job-msg").textContent = "";
    const cmd = $("job-cmd").value.trim();
    if (!cmd) {
      setError("jobs-error", "请输入要执行的命令");
      return;
    }
    const payload = { cmd };
    const cwd = $("job-cwd").value.trim();
    if (cwd) payload.cwd = cwd;
    const timeoutRaw = $("job-timeout").value.trim();
    if (timeoutRaw) {
      const timeout = Number(timeoutRaw);
      if (!(timeout > 0)) {
        setError("jobs-error", "超时必须是正数（秒）");
        return;
      }
      payload.timeout = timeout;
    }
    const submit = $("job-form").querySelector('button[type="submit"]');
    submit.disabled = true;
    try {
      const { data } = await request("/__jobs", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      }, { control: true });
      $("job-msg").textContent = `已创建任务 ${data.id}（${data.status}）`;
      $("job-cmd").value = "";
      await loadJobs();
    } catch (err) {
      setError("jobs-error", `创建任务失败：${err.message}`);
    } finally {
      submit.disabled = false;
    }
  }

  async function cancelJob(jobId) {
    setError("jobs-error", "");
    try {
      await request(`/__jobs/${encodeURIComponent(jobId)}/cancel`, { method: "POST" }, { control: true });
      $("job-msg").textContent = `已取消任务 ${jobId}`;
      await loadJobs();
    } catch (err) {
      setError("jobs-error", `取消任务失败：${err.message}`);
    }
  }

  function appendLog(text) {
    if (!text) return;
    const pre = $("job-log");
    const atBottom = pre.scrollHeight - pre.scrollTop - pre.clientHeight < 40;
    pre.textContent += text;
    if (atBottom) pre.scrollTop = pre.scrollHeight;
  }

  function delay(ms) {
    return new Promise((resolve) => setTimeout(resolve, ms));
  }

  function stopLogStream() {
    if (state.logAbort) {
      state.logAbort.abort();
      state.logAbort = null;
    }
    const stop = $("log-stop");
    if (stop) stop.disabled = true;
  }

  async function showJobLogs(jobId, follow) {
    stopLogStream();
    state.selectedJob = jobId;
    $("log-job-id").textContent = jobId;
    $("job-log").textContent = "";
    $("log-status").textContent = follow ? "连接中…" : "加载中…";
    setError("logs-error", "");
    $("log-refresh").disabled = false;
    $("log-follow").disabled = false;
    $("log-stop").disabled = !follow;
    if (follow) {
      try {
        await followJobLogs(jobId);
      } catch (err) {
        if (err.name === "AbortError") return;
        setError("logs-error", `跟随日志失败：${err.message}`);
        $("log-status").textContent = "";
      }
      return;
    }
    try {
      const { resp } = await request(`/__jobs/${encodeURIComponent(jobId)}/logs`, {}, { control: true });
      const text = await resp.text();
      $("job-log").textContent = text;
      $("log-status").textContent = `已加载 ${text.length} 字符`;
    } catch (err) {
      setError("logs-error", `加载日志失败：${err.message}`);
      $("log-status").textContent = "";
    }
  }

  async function followJobLogs(jobId) {
    const controller = new AbortController();
    state.logAbort = controller;
    let offset = 0;

    while (!controller.signal.aborted) {
      const headers = new Headers();
      if (state.token) headers.set("X-Exec-Token", state.token);
      let resp;
      try {
        resp = await fetch(
          `/__jobs/${encodeURIComponent(jobId)}/logs?follow=1&offset=${offset}`,
          { headers, signal: controller.signal, cache: "no-store" },
        );
      } catch (err) {
        if (controller.signal.aborted || err.name === "AbortError") return;
        $("log-status").textContent = "日志流连接中断，2 秒后重连…";
        await delay(2000);
        continue;
      }
      if (!resp.ok) {
        throw new Error(await responseError(resp));
      }
      $("log-status").textContent = "实时跟随中…";
      const reader = resp.body.getReader();
      const decoder = new TextDecoder();
      let buffer = "";
      let eventName = "";
      let pendingId = null;
      let dataLines = [];
      let ended = false;
      let endInfo = null;

      try {
        while (!controller.signal.aborted) {
          const { value, done } = await reader.read();
          if (done) break;
          buffer += decoder.decode(value, { stream: true });
          let nl;
          while ((nl = buffer.indexOf("\n")) >= 0) {
            let line = buffer.slice(0, nl);
            buffer = buffer.slice(nl + 1);
            if (line.endsWith("\r")) line = line.slice(0, -1);
            if (line === "") {
              if (dataLines.length || eventName) {
                const data = dataLines.join("\n");
                if (pendingId !== null) offset = pendingId;
                if (eventName === "end") {
                  ended = true;
                  try {
                    endInfo = JSON.parse(data);
                  } catch (_) {
                    endInfo = {};
                  }
                  break;
                }
                appendLog(data);
              }
              eventName = "";
              pendingId = null;
              dataLines = [];
              continue;
            }
            if (line.startsWith(":")) continue;
            const sep = line.indexOf(":");
            const field = sep >= 0 ? line.slice(0, sep) : line;
            let valueText = sep >= 0 ? line.slice(sep + 1) : "";
            if (valueText.startsWith(" ")) valueText = valueText.slice(1);
            if (field === "event") eventName = valueText;
            else if (field === "data") dataLines.push(valueText);
            else if (field === "id" && /^\d+$/.test(valueText)) pendingId = Number(valueText);
          }
          if (ended) break;
        }
      } finally {
        reader.cancel().catch(() => {});
      }

      if (controller.signal.aborted) return;
      if (ended) {
        const code = endInfo && endInfo.exit_code !== null && endInfo.exit_code !== undefined
          ? `，退出码 ${endInfo.exit_code}` : "";
        const timeout = endInfo && endInfo.timed_out ? "（超时）" : "";
        $("log-status").textContent = `任务结束：${(endInfo && endInfo.status) || "unknown"}${code}${timeout}`;
        loadJobs({ silent: true });
        return;
      }
      $("log-status").textContent = "日志流已断开，正在重连…";
      await delay(1000);
    }
  }

  // -----------------------------------------------------------------------
  // Files
  // -----------------------------------------------------------------------

  async function downloadFromUrl(url, filename) {
    const headers = new Headers();
    if (state.token) headers.set("X-Exec-Token", state.token);
    const head = await fetch(url, { method: "HEAD", headers, cache: "no-store" });
    if (!head.ok) {
      const detailResp = await fetch(url, { headers, cache: "no-store" });
      throw new Error(await responseError(detailResp));
    }
    const length = head.headers.get("Content-Length");
    if (state.token) {
      const resp = await fetch(url, { headers, cache: "no-store" });
      if (!resp.ok) throw new Error(await responseError(resp));
      const blob = await resp.blob();
      const objectUrl = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = objectUrl;
      a.download = filename || "download";
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(objectUrl), 60000);
    } else {
      const a = document.createElement("a");
      a.href = url;
      if (filename) a.download = filename;
      document.body.appendChild(a);
      a.click();
      a.remove();
    }
    return length ? Number(length) : null;
  }

  async function uploadFile(event) {
    event.preventDefault();
    setError("files-error", "");
    $("upload-result").textContent = "";
    const remote = $("upload-path").value.trim();
    const file = $("upload-file").files[0];
    if (!remote || !file) {
      setError("files-error", "请填写服务器端目标路径并选择本地文件");
      return;
    }
    const submit = $("upload-form").querySelector('button[type="submit"]');
    submit.disabled = true;
    $("upload-result").textContent = `上传中… ${file.name}`;
    try {
      const { data } = await request(
        `/__upload?path=${encodeURIComponent(remote)}`,
        { method: "POST", headers: { "Content-Type": "application/octet-stream" }, body: file },
        { control: true },
      );
      $("upload-result").textContent = `上传完成：${data.path}（${formatBytes(data.size)}）sha256=${data.sha256}`;
      $("upload-file").value = "";
    } catch (err) {
      $("upload-result").textContent = "";
      setError("files-error", `上传失败：${err.message}`);
    } finally {
      submit.disabled = false;
    }
  }

  async function downloadFile(event) {
    event.preventDefault();
    setError("files-error", "");
    $("download-result").textContent = "";
    const remote = $("download-path").value.trim();
    if (!remote) {
      setError("files-error", "请填写服务器端文件路径");
      return;
    }
    const submit = $("download-form").querySelector('button[type="submit"]');
    submit.disabled = true;
    try {
      const url = `/__download?path=${encodeURIComponent(remote)}`;
      const size = await downloadFromUrl(url, remote.split("/").pop());
      $("download-result").textContent = `已开始下载：${remote}${size ? "（" + formatBytes(size) + "）" : ""}`;
    } catch (err) {
      setError("files-error", `下载失败：${err.message}`);
    } finally {
      submit.disabled = false;
    }
  }

  // -----------------------------------------------------------------------
  // Diagnostics
  // -----------------------------------------------------------------------

  function summarizeCheck(name, check) {
    if (check.cores != null) {
      let text = `${check.cores} 核`;
      if (Array.isArray(check.loadavg) && check.loadavg.length) text += `，负载 ${check.loadavg.join(" / ")}`;
      return text;
    }
    if (check.available_bytes != null) {
      return `可用 ${formatBytes(check.available_bytes)} / 总计 ${formatBytes(check.total_bytes)}`;
    }
    if (Array.isArray(check.filesystems)) {
      return check.filesystems.map((fs) => {
        if (fs.inodes_total != null) return `${fs.role || "?"} 已用 inode ${fs.inodes_used_percent ?? 0}%`;
        return `${fs.role || "?"} 剩余 ${formatBytes(fs.free_bytes)}`;
      }).join("；");
    }
    if (Array.isArray(check.listening)) return `${check.listening.length} 个监听端口`;
    if (Array.isArray(check.upstreams)) {
      return check.upstreams.map((item) => `${item.upstream} ${item.tcp || item.status || ""}`).join("；");
    }
    if (Array.isArray(check.addresses)) return check.addresses.join(", ");
    if (check.code != null) return `HTTP ${check.code}`;
    if (check.nginx || check.wbexec) {
      return ["nginx", "wbexec", "edge", "workbench"]
        .filter((n) => check[n])
        .map((n) => `${n} ${check[n].running ? "up" : "down"}`)
        .join("，");
    }
    if (Array.isArray(check.interfaces)) {
      return check.interfaces.map((item) => `${item.name} ${(item.addresses || []).join(",")}`).join("；");
    }
    return "";
  }

  function renderDiagnostics(report) {
    const list = $("diag-list");
    list.innerHTML = "";
    const checks = report.checks || {};
    for (const [name, check] of Object.entries(checks)) {
      const card = document.createElement("article");
      card.className = "diag-card";
      const head = document.createElement("div");
      head.className = "diag-head";
      const title = document.createElement("span");
      title.className = "diag-name";
      title.textContent = name;
      head.appendChild(title);
      const right = document.createElement("span");
      right.appendChild(badge(check.status || "unknown", statusClass(check.status)));
      if (check.ms != null) {
        const ms = document.createElement("span");
        ms.className = "muted";
        ms.textContent = ` ${check.ms} ms`;
        right.appendChild(ms);
      }
      head.appendChild(right);
      card.appendChild(head);

      const detail = check.error || check.reason || summarizeCheck(name, check) || (check.status || "");
      const summary = document.createElement("div");
      summary.className = "diag-summary";
      summary.textContent = detail;
      card.appendChild(summary);

      const details = document.createElement("details");
      const summaryNode = document.createElement("summary");
      summaryNode.textContent = "原始 JSON";
      details.appendChild(summaryNode);
      const pre = document.createElement("pre");
      pre.textContent = JSON.stringify(check, null, 2);
      details.appendChild(pre);
      card.appendChild(details);
      list.appendChild(card);
    }
    const failed = (report.summary && report.summary.failed) || [];
    $("diag-status").textContent = `生成于 ${report.generated_at || "-"}，耗时 ${report.elapsed_ms ?? "-"} ms`
      + (failed.length ? `，失败项：${failed.join(", ")}` : "，全部检查正常");
  }

  async function loadDiagnostics() {
    setError("diagnostics-error", "");
    const btn = $("diag-btn");
    btn.disabled = true;
    $("diag-status").textContent = "诊断中…";
    try {
      const network = $("diag-no-network").checked ? "0" : "1";
      const { data } = await request(`/workbench/api/diagnostics?network=${network}`);
      renderDiagnostics(data);
    } catch (err) {
      $("diag-status").textContent = "";
      setError("diagnostics-error", `诊断失败：${err.message}`);
    } finally {
      btn.disabled = false;
    }
  }

  // -----------------------------------------------------------------------
  // Wiring
  // -----------------------------------------------------------------------

  async function refreshAll() {
    setError("global-error", "");
    await Promise.all([loadHealth(), loadServices(), loadJobs()]);
  }

  function init() {
    $("token-input").value = state.token;
    $("token-input").addEventListener("input", (event) => {
      state.token = event.target.value.trim();
      if (state.token) sessionStorage.setItem("wb-exec-token", state.token);
      else sessionStorage.removeItem("wb-exec-token");
    });

    $("refresh-all").addEventListener("click", refreshAll);
    $("refresh-services").addEventListener("click", loadServices);
    $("refresh-jobs").addEventListener("click", () => loadJobs());
    $("job-form").addEventListener("submit", createJob);
    $("upload-form").addEventListener("submit", uploadFile);
    $("download-form").addEventListener("submit", downloadFile);
    $("diag-btn").addEventListener("click", loadDiagnostics);

    $("log-refresh").addEventListener("click", () => {
      if (state.selectedJob) showJobLogs(state.selectedJob, false);
    });
    $("log-follow").addEventListener("click", () => {
      if (state.selectedJob) showJobLogs(state.selectedJob, true);
    });
    $("log-stop").addEventListener("click", () => {
      stopLogStream();
      $("log-status").textContent = "已停止跟随";
    });

    refreshAll();
    setInterval(() => {
      if (!document.hidden) loadJobs({ silent: true });
    }, 5000);
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();

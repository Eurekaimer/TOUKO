async function memberOperation(action, members, options = {}) {
  const results = [];
  const failed = [];
  for (const member of members) {
    options.progress?.(member, results.length);
    try {
      // Capacity and clone state are advisory; the requested operation must
      // perform its own authoritative checks.
      if (member.error && !member.location) throw new Error(member.error);
      if (options.skipUninitialized && !member.initialized)
        throw new Error("尚未初始化");
      const progress = action === "commit"
        ? commitProgress(member, results.length, members.length)
        : options.onUpdate;
      const value = await options.run(member, progress);
      results.push({ workspace: member.id, ok: true, message: options.describe?.(value) || "完成", value });
    } catch (error) {
      failed.push(member.id);
      results.push({ workspace: member.id, ok: false, error: error.message });
    }
  }
  operationRetry = { results, failed, action: options.action || action };
  return { results, failed };
}
async function publishMembers(members, message) {
  if (busy || !message) return;
  if (!$("pending-dialog").open) openPending();
  pendingItems.clear();
  for (const ring of pendingRings.values()) {
    ring.parentNode.querySelector(".pending-copy")?.remove();
    updateRing(ring, "queued", 0);
  }
  const value = await runMemberOperation("commit", {
    members,
    run: async (member, onProgress) => {
      const result = await apiMember(member, "commit", { message, prefer_cloudflare: true }, onProgress);
      if (result.mode === "cloudflare_fast") {
        trackArchive(result.background_job);
        toast("Cloudflare R2 已就绪，链接立即可用；GitHub 正在后台归档");
      }
      return result;
    },
    describe: (result) => {
      if (result.mode === "cloudflare_fast") return "Cloudflare R2 已就绪";
      const head = `HEAD ${String(result.head || "").slice(0, 8)}`;
      const note = cloudflareResultNote(result.cloudflare);
      return `${result.change_count || 0} 项修改 · ${head}${note ? ` · ${note}` : ""}`;
    },
  });
  if (!value || value.failed.length) return;
  const direct = value.results.filter((row) => row.value.mode !== "cloudflare_fast");
  if (direct.some((row) => cloudflareResultNote(row.value.cloudflare))) {
    toast("GitHub 已发布；Cloudflare 镜像未完成，请用「同步 Cloudflare」重试（不会重复提交）。");
  } else if (direct.length === value.results.length) {
    const changes = direct.reduce((total, row) => total + (row.value.change_count || 0), 0);
    toast(`${changes} 项修改已提交到 ${direct.length} 个仓库`);
  }
}
async function runMemberOperation(action, options = {}) {
  const members = options.members || view.members.filter((member) => member.location);
  if (!members.length) {
    toast("还没有可操作的仓库成员。");
    return null;
  }
  clearError("page-error");
  clearError("pending-error");
  setBusy(true);
  const publishing = action === "commit";
  const progress = publishing ? $("pending-progress-area") : $("operation-progress");
  const progressParent = progress.parentNode;
  const progressNext = progress.nextSibling;
  const activeDialog = document.querySelector("dialog[open]");
  if (activeDialog && !publishing) activeDialog.append(progress);
  const started = Date.now();
  let current = members[0];
  let completed = 0;
  let lastPhase = "";
  let currentProgress = null;
  let sample = null;
  let finished = "";
  const progressLog = [];
  const labels = {
    preparing: "检查同步状态",
    recovering: "核对上次未完成的发布",
    "local-copy": "准备本地 Git 仓库",
    "network-attempt": "连接远程仓库",
    retry: "30 秒没有数据，准备重新连接",
    counting: "远程正在统计对象",
    compressing: "远程正在压缩对象",
    receiving: "正在接收 Git 对象",
    resolving: "正在校验并解析对象",
    checkout: "正在更新本地文件",
    indexing: "正在读取仓库并更新索引",
  };
  const elapsed = () => Math.floor((Date.now() - started) / 1000);
  const onUpdate = (update) => {
    if (!update || !labels[update.phase]) return;
    currentProgress = update;
    const key = `${update.phase}:${update.attempt || ""}`;
    if (key !== lastPhase) {
      const attempt = update.attempt ? `（第 ${update.attempt}/${update.max_attempts} 次）` : "";
      progressLog.push(`${elapsed()} 秒 · ${labels[update.phase]}${attempt}`);
      if (progressLog.length > 12) progressLog.shift();
      lastPhase = key;
      sample = null;
    }
    if (update.total > 0 && update.current >= 0) {
      const now = Date.now();
      if (!sample || sample.total !== update.total || update.current < sample.first) {
        sample = { total: update.total, first: update.current, firstAt: now, last: update.current, changedAt: now };
      } else if (update.current > sample.last) {
        sample.last = update.current;
        sample.changedAt = now;
      }
    }
    renderProgress();
  };
  const renderProgress = () => {
    if (publishing) {
      $("pending-elapsed").textContent = `已用 ${elapsed()} 秒`;
      return;
    }
    const heading = `${memberName(current.id)} · 已处理 ${completed}/${members.length} 个仓库 · 已用 ${elapsed()} 秒`;
    if (action !== "sync") {
      progress.textContent = `${heading}。正在等待仓库操作完成。`;
      return;
    }
    const phase = currentProgress?.phase || "preparing";
    const count = currentProgress?.total ? ` ${currentProgress.current}/${currentProgress.total}` : "";
    const now = Date.now();
    let estimate = "该阶段剩余时间暂无法估算";
    if (sample && sample.last > sample.first && now - sample.firstAt >= 3000 && now - sample.changedAt < 5000) {
      const seconds = Math.ceil((sample.total - sample.last) * (now - sample.firstAt) / (sample.last - sample.first) / 1000);
      estimate = `该阶段预计剩余约 ${seconds} 秒（按已处理对象估算）`;
    }
    const next = phase === "indexing" ? "等待索引和同步完成"
      : current.location?.backend === "github" ? "更新本地副本、读取仓库并更新索引"
        : "读取本地仓库并更新索引";
    progress.textContent = `${heading}。\n${finished || `当前：${labels[phase] || "等待同步"}${count} · ${estimate}。`}\n${finished ? "" : `后续：${next}；总剩余时间未知。\n`}操作日志：\n${progressLog.join("\n") || "等待仓库操作开始。"}`;
  };
  progress.hidden = false;
  renderProgress();
  const timer = setInterval(renderProgress, 1000);
  let value;
  try {
    value = await memberOperation(action, members, {
      ...options,
      onUpdate,
      progress: (member, count) => {
        current = member;
        completed = count;
        lastPhase = "";
        currentProgress = null;
        sample = null;
        renderProgress();
      },
    });
  } finally {
    clearInterval(timer);
    if (action !== "sync") progress.hidden = true;
    if (!publishing) progressParent.insertBefore(progress, progressNext);
    if (publishing && value && !value.failed.length) {
      $("commit-message").value = "";
      $("pending-dialog").close();
      setBusy(false);
    }
    try {
      await refreshState();
    } catch (error) {
      showError("page-error", `操作已执行，但刷新失败。请刷新确认状态。\n${error.message}`);
    }
    if (!publishing || !value || value.failed.length) setBusy(false);
  }
  if (!value) return null;
  if (action === "sync") {
    completed = members.length;
    finished = value.failed.length ? "同步未完成，请查看失败原因。" : "同步完成。";
    progressLog.push(`${elapsed()} 秒 · ${finished}`);
    renderProgress();
  }
  if (value.failed.length) {
    const details = value.results.filter((row) => !row.ok)
      .map((row) => `${memberName(row.workspace)}：${row.error || "操作失败"}`).join("\n");
    const message = `${value.failed.length} 个仓库成员未完成：\n${details}\n请检查原因后只重试失败成员。`;
    showError("page-error", message);
    if ($("pending-dialog").open) showError("pending-error", message);
    toast("操作未完成，请查看失败原因。");
    return value;
  }
  if (options.success) toast(options.success);
  return value;
}

function renderPreviewChoices(field, selected) {
  const target = $(`edit-${field}`);
  target.replaceChildren();
  const entries = counts(field).sort(([a, ac], [b, bc]) => bc - ac || a.localeCompare(b, "zh-CN"));
  for (const [name, count] of entries) addPreviewChoice(target, name, selected.includes(name), count);
  if (!entries.length) target.append(element("p", "choice-empty", "暂无已有选项"));
}
function addPreviewChoice(target, name, checked, count) {
  const label = element("label", "choice-option");
  const input = document.createElement("input");
  input.type = "checkbox";
  input.value = name;
  input.checked = checked;
  label.append(input, element("span", "", name));
  if (count) label.append(element("small", "muted", String(count)));
  target.append(label);
}
function addPreviewValues(field, inputID) {
  const target = $(`edit-${field}`);
  for (const name of list($(inputID).value)) {
    const existing = [...target.querySelectorAll("input")].find((input) => input.value === name);
    if (existing) existing.checked = true;
    else {
      target.querySelector(".choice-empty")?.remove();
      addPreviewChoice(target, name, true);
    }
  }
  $(inputID).value = "";
}
function selectedPreviewValues(field) {
  return [...$(`edit-${field}`).querySelectorAll("input:checked")].map((input) => input.value);
}

let previewToastTimer;
async function openOriginal() {
  const entry = viewForKey(currentKey);
  const trigger = $("preview-open-external");
  if (!entry || trigger.disabled) return;
  trigger.disabled = true;
  clearError("edit-error");
  try {
    const data = await api(`assets/${entry.asset.id}/open`, {}, assetPrefix(entry));
    if (data.mode === "browser" && data.url) {
      window.open(data.url, "_blank", "noopener,noreferrer");
    } else if (data.mode === "desktop") {
      const notice = $("preview-toast");
      clearTimeout(previewToastTimer);
      notice.textContent = "已用系统默认程序打开原图";
      notice.hidden = false;
      previewToastTimer = setTimeout(() => { notice.hidden = true; }, 2400);
    } else {
      throw new Error("无法打开原图。");
    }
  } catch (error) {
    showError("edit-error", error);
  } finally {
    trigger.disabled = false;
  }
}
function openPreview(key) {
  const entry = viewForKey(key);
  if (!entry) return;
  currentKey = key;
  const { asset } = entry;
  const member = memberForAsset(entry);
  $("preview-toast").hidden = true;
  $("preview-image-error").hidden = true;
  $("preview-image").hidden = false;
  $("preview-image").src = imageURL(entry);
  $("preview-image").alt = asset.title || asset.original_name;
  $("asset-path").textContent = assetPath(asset);
  $("edit-title").value = asset.title;
  renderPreviewChoices("tags", asset.tags);
  renderPreviewChoices("collections", asset.collections);
  $("new-tag").value = "";
  $("new-collection").value = "";
  $("preview-state").className = `asset-state ${entry.state}`;
  $("preview-state").textContent = stateNames[entry.state];
  $("asset-metadata").replaceChildren();
  for (const [label, value] of [
    ["来源仓库", view.members.length > 1 ? memberName(entry.workspace) : null],
    ["仓库文件名", repositoryName(asset)],
    ["原始文件名", asset.original_name],
    ["命名空间", asset.namespace],
    ["格式", asset.object.mime],
    ["尺寸", `${asset.object.width} × ${asset.object.height}`],
    ["大小", bytes(asset.object.size)],
    ["Asset ID", asset.id],
    ["SHA-256", asset.object.hash || "未计算"],
    ["添加时间", new Date(asset.created_at).toLocaleString("zh-CN")],
    ["修改时间", new Date(asset.updated_at).toLocaleString("zh-CN")],
  ]) {
    if (value === null) continue;
    $("asset-metadata").append(
      element("dt", "", label),
      element("dd", "", value),
    );
  }
  const location = member?.location;
  const publicGitHub = location?.backend === "github" && !location.private;
  const cloudflare = location?.backend === "github" && !!member.cloudflare?.enabled;
  // A private GitHub repository still has no GitHub/jsDelivr URL, but an
  // explicitly enabled Cloudflare mirror is a deliberate public surface.
  const showDelivery = publicGitHub || (location?.backend === "github" && !!location.private && cloudflare);
  $("delivery-controls").hidden = !showDelivery;
  $("delivery-unavailable").hidden = showDelivery;
  clearError("edit-error");
  preferPublishedLink(member, entry);
  updateDeliveryControls();
  showDialog("preview-dialog");
  void loadDeliveryURL();
}
function pendingGroups() {
  const groups = new Map();
  for (const entry of view.changes) {
    if (!groups.has(entry.workspace)) groups.set(entry.workspace, []);
    groups.get(entry.workspace).push(entry.change);
  }
  return groups;
}
const publishPhases = {
  preparing: "正在准备发布",
  cloudflare: "优先上传到 Cloudflare R2",
  github_blobs: "正在上传到 GitHub",
  github_meta: "正在提交并归档",
  github_finalize: "正在提交并归档",
  done: "发布完成",
};
function etaText(seconds) {
  return seconds == null ? "正在估算剩余时间…" : `预计剩余 ${seconds} 秒`;
}
function publishPercent(p) {
  const fraction = p.bytes_total ? p.bytes_done / p.bytes_total : p.total ? p.completed / p.total : 0;
  return Math.round(fraction * 100);
}
function updateRing(ring, status, percent) {
  ring.dataset.status = status;
  const labels = { queued: "等待上传", uploading: `上传中 ${percent}%`, done: "完成", failed: "失败" };
  ring.setAttribute("aria-label", labels[status]);
  ring.querySelector(".ring-value").setAttribute("stroke-dashoffset",
    status === "failed" || status === "done" ? 0 : 100 - percent);
}
function publishRing(status = "queued", percent = 0) {
  const ring = $("publish-ring").content.firstElementChild.cloneNode(true);
  updateRing(ring, status, percent);
  return ring;
}

const pendingRings = new Map();
const pendingItems = new Map();
function updatePendingItem(key, p) {
  const ring = pendingRings.get(key);
  if (!ring) return;
  pendingItems.set(key, p);
  updateRing(ring, p.item_status, p.item_percent);
  if (p.item_status !== "done" || !p.url || ring.parentNode.querySelector(".pending-copy")) return;
  const copy = button("复制链接", "text-button pending-copy", async () => {
    try {
      await writeClipboard(p.url);
      copy.textContent = "已复制";
    } catch (error) {
      showError("pending-error", error);
    }
  });
  ring.before(copy);
}
function commitProgress(member, index, count) {
  let last = {};
  const active = new Map();
  const update = (p, event = {}) => {
    if (p.total) last = p;
    if (count === 1 && event.elapsed_ms != null)
      $("pending-elapsed").textContent = `已用 ${Math.floor(event.elapsed_ms / 1000)} 秒`;
    if (p.asset_id && p.item_status) {
      updatePendingItem(keyOfID(member.id, p.asset_id), p);
      if (p.item_status === "uploading") active.set(p.asset_id, p.asset_name || p.object_path);
      else active.delete(p.asset_id);
    }
    const percent = Math.round((100 * index + (p.phase === "done" ? 100 : publishPercent(last))) / count);
    const prefix = count > 1 ? `${memberName(member.id)} (${index + 1}/${count}) · ` : "";
    $("pending-phase").textContent = prefix + (publishPhases[p.phase] || p.message);
    $("pending-progress").value = percent;
    $("pending-counts").textContent = `${percent}% · 已上传 ${last.completed || 0} / ${last.total || 0} 张`;
    $("pending-active").textContent = active.values().next().value || "";
    $("pending-eta").textContent = etaText(event.eta_seconds);
  };
  update({ phase: "preparing" });
  return update;
}

const archiveJobs = new Map();
let archiveTimer;
let archiveVersion = 0;
function renderArchivePanel() {
  const panel = $("archive-jobs");
  if (!$("archive-status").open) return;
  const sections = new Map(Array.from(panel.children, (node) => [node.dataset.workspace, node]));
  for (const job of archiveJobs.values()) {
    const id = job.workspace_id;
    let section = sections.get(id);
    sections.delete(id);
    if (!section || section.dataset.state !== job.state || section.dataset.started !== job.started_at) {
      section?.remove();
      section = element("section");
      section.dataset.workspace = id;
      section.dataset.state = job.state;
      section.dataset.started = job.started_at;
      section.append(element("strong", "", `${memberName(id)} · ${job.commit_message}`), element("div"));
      if (job.state === "failed") {
        const retry = button("重试归档", "text-button", async () => {
          retry.disabled = true;
          try {
            trackArchive(await apiMember(memberByID(id), "publish/retry", {}));
          } catch (error) {
            retry.disabled = false;
            toast(error.message);
          }
        });
        section.append(element("p", "notice error", job.error), retry);
      }
      section.append(element("div", "archive-items"));
      panel.append(section);
    }
    section.children[1].textContent = `${publishPhases[job.phase] || job.message} · ${job.completed}/${job.total}`;
    const list = section.lastElementChild;
    for (const [i, item] of (job.items || []).entries()) {
      let row = list.children[i];
      if (!row) {
        row = element("div", "archive-item");
        row.append(element("span"), publishRing());
        list.append(row);
      }
      row.firstElementChild.textContent = item.name || item.asset_id;
      updateRing(row.lastElementChild, item.status, item.percent);
    }
  }
  for (const section of sections.values()) section.remove();
}
function trackArchive(...jobs) {
  ++archiveVersion;
  clearTimeout(archiveTimer);
  let completed = false;
  for (const job of jobs) {
    const id = job.workspace_id;
    if (job.state === "succeeded" && archiveJobs.get(id)?.state === "running") completed = true;
    if (job.state === "running" || job.state === "failed") archiveJobs.set(id, job);
    else archiveJobs.delete(id);
  }
  const status = $("archive-status");
  const all = [...archiveJobs.values()];
  const failed = all.find((job) => job.state === "failed");
  const running = all.filter((job) => job.state === "running");
  status.hidden = !all.length;
  if (status.hidden) {
    status.open = false;
    $("archive-jobs").replaceChildren();
  } else {
    const summary = status.querySelector("summary");
    if (!summary.querySelector("svg")) summary.prepend(publishRing());
    status.classList.toggle("failed", !!failed);
    const total = running.reduce((n, job) => n + job.total, 0);
    const done = running.reduce((n, job) => n + job.completed, 0);
    const eta = running.length && running.every((job) => job.eta_seconds != null)
      ? Math.max(...running.map((job) => job.eta_seconds)) : null;
    const detail = total ? `${done}/${total} · ${etaText(eta)}` : publishPhases[running[0]?.phase] || "正在准备归档";
    $("archive-label").textContent = failed ? "后台 GitHub 归档失败" : `后台归档 GitHub · ${detail}`;
    summary.title = failed?.error || "";
    updateRing(summary.firstElementChild, failed ? "failed" : "uploading",
      total ? Math.round(100 * done / total) : 0);
    renderArchivePanel();
  }
  if (running.length) archiveTimer = setTimeout(pollArchive, 750);
  if (completed) {
    toast("后台 GitHub 归档已完成");
    void refreshState().catch((error) => showError("page-error", error));
  }
}
async function pollArchive() {
  const version = archiveVersion;
  try {
    const result = await api("publish/status");
    if (version === archiveVersion) trackArchive(...(result.members || [result]));
  } catch (error) {
    if (version !== archiveVersion) return;
    if ([...archiveJobs.values()].some((job) => job.state === "running"))
      archiveTimer = setTimeout(pollArchive, 750);
    else showError("page-error", error);
  }
}
function renderPending() {
  const pending = view.changes.length;
  $("pending-count").textContent = pending;
  const bases = view.members.filter((member) => member.base_head);
  $("pending-base").textContent = bases.length
    ? `基于 ${bases.map((member) => `${memberName(member.id)} HEAD ${member.base_head.slice(0, 8)}`).join("、")}`
    : "还没有提交过";
  const publications = view.members.filter((member) => member.publication);
  $("publication-warning").hidden = !publications.length;
  if (publications.length)
    $("publication-warning").textContent = publications
      .map((member) => `${memberName(member.id)}：发布结果未确认（${member.publication.candidate_head}），请先同步。`)
      .join("\n");
  $("pending-list").replaceChildren();
  pendingRings.clear();
  for (const { workspace, change } of view.changes) {
    const row = element("div", "pending-row");
    const detail = element("div");
    detail.append(
      element(
        "strong",
        "",
        change.asset?.title ||
          change.asset?.original_name ||
          `移除图片 ${change.asset_id.slice(0, 8)}`,
      ),
      element("small", "", `${memberName(workspace)} · ${change.asset_id}`),
    );
    row.append(
      element("span", `change-label ${change.kind}`, changeNames[change.kind]),
      detail,
    );
    const key = keyOfID(workspace, change.asset_id);
    if (viewForKey(key)) {
      const edit = button("编辑图片信息", "text-button pending-edit", () => openPreview(key));
      edit.setAttribute("aria-label", `编辑 ${change.asset?.title || change.asset?.original_name || change.asset_id} 的图片信息`);
      row.append(edit);
    }
    row.dataset.assetKey = key;
    const ring = publishRing();
    pendingRings.set(key, ring);
    row.append(ring);
    if (pendingItems.has(key)) updatePendingItem(key, pendingItems.get(key));
    $("pending-list").append(row);
  }
  if (!view.changes.length)
    $("pending-list").append(
      element(
        "p",
        "pending-empty",
        publications.length ? "发布日志还没恢复，请先同步。" : "没有待发布的修改。",
      ),
    );
  for (const key of pendingItems.keys()) if (!pendingRings.has(key)) pendingItems.delete(key);
  renderOperationResults();
}
function renderOperationResults() {
  const panel = $("operation-panel");
  if (!panel) return;
  const target = $("operation-results");
  const pendingResults = $("pending-member-results");
  pendingResults?.replaceChildren();
  $("retry-pending").hidden = busy || !operationRetry?.failed.length;
  if (pendingResults) pendingResults.hidden = !operationRetry;
  target.replaceChildren();
  if (!operationRetry) {
    panel.hidden = true;
    return;
  }
  panel.hidden = false;
  for (const row of operationRetry.results) {
    const item = element("div", `member-result ${row.ok ? "ok" : "error"}`);
    item.append(
      element("strong", "", memberName(row.workspace)),
      element(
        "span",
        "muted",
        row.ok ? row.message || "完成" : row.error || "失败",
      ),
    );
    target.append(item);
    pendingResults?.append(item.cloneNode(true));
  }
  $("retry-operation").hidden = busy || !operationRetry.failed.length;
  $("retry-operation").textContent = `重试失败成员（${operationRetry.failed.length}）`;
}
function openPending() {
  if (!view) return;
  renderPending();
  clearError("pending-error");
  closeNavigation();
  showDialog("pending-dialog", "commit-message");
}
function confirm(title, description, action) {
  $("confirm-heading").textContent = title;
  $("confirm-description").textContent = description;
  clearError("confirm-error");
  confirmOperation = action;
  showDialog("confirm-dialog", "confirm-action");
}
function removeAssets(keys) {
  if (!keys.length) return;
  const groups = new Map();
  for (const key of keys) {
    const { workspace, assetID } = splitKey(key);
    if (!groups.has(workspace)) groups.set(workspace, []);
    groups.get(workspace).push(assetID);
  }
  confirm(
    "移除所选图片？",
    `将从 ${groups.size} 个仓库移除 ${keys.length} 张图片到待发布的移除列表；提交后它们才会从仓库的最新版本里消失。\n本机的原始文件不会被删除，Git 历史也不会被清除。`,
    async () => {
      const results = [];
      const failed = [];
      for (const [workspace, selectors] of groups) {
        const member = memberByID(workspace);
        try {
          if (!member) throw new Error("成员已不在当前图库中");
          await apiMember(member, "remove", { selectors });
          results.push({ workspace, ok: true, message: `移除 ${selectors.length} 张` });
        } catch (error) {
          failed.push(workspace);
          results.push({ workspace, ok: false, error: error.message });
        }
      }
      operationRetry = { results, failed, action: "remove", selection: groups };
      $("confirm-dialog").close();
      if (keys.includes(currentKey)) $("preview-dialog").close();
      try {
        await refreshState();
      } catch (error) {
        showError("page-error", error);
      }
      if (failed.length) toast(`${failed.length} 个仓库移除失败，请查看结果`);
      else toast("已加入待发布的移除列表");
    },
  );
}

async function mutate(action, errorId, success) {
  if (busy) return null;
  clearError(errorId);
  setBusy(true);
  let result;
  try {
    result = await action();
  } catch (error) {
    showError(errorId, error);
    setBusy(false);
    return null;
  }
  try {
    await refreshState();
  } catch (error) {
    showError(
      "page-error",
      `操作已完成，但刷新失败。请刷新确认当前状态，不要重复提交。\n${error.message}`,
    );
  }
  setBusy(false);
  if (success) toast(success);
  return result;
}
// normalize turns both server shapes into one view: a library returns members,
// a single workspace is simply its own only member. Nothing invents a shared
// head, location, or publication for a library.
function normalize(raw) {
  const members = raw.members || [
    {
      id: raw.workspace,
      url: viewPrefix + "/",
      csrf: raw.csrf,
      location: raw.location,
      initialized: raw.initialized,
      head: raw.head,
      base_head: raw.base_head,
      assets: raw.assets,
      changes: raw.changes,
      publication: raw.publication,
      local_read: raw.local_read,
      capacity: null,
      cloudflare: raw.cloudflare,
      error: null,
    },
  ];
  const assets = [];
  for (const entry of raw.assets || []) {
    assets.push({ workspace: entry.workspace || raw.workspace, state: entry.state, asset: entry.asset });
  }
  const changes = (raw.changes || []).map((entry) => {
    if (entry && entry.change) return { workspace: entry.workspace, change: entry.change };
    return { workspace: raw.workspace, change: entry };
  });
  return {
    kind: raw.kind || "workspace",
    library: raw.library || null,
    csrf: raw.csrf,
    version: raw.version || "dev",
    commit: raw.commit || "",
    members,
    assets,
    changes,
    auth: raw.auth || { configured: false, source: "", login: "" },
  };
}
async function refreshState() {
  const sequence = ++refreshSequence;
  const next = normalize(await api("state"));
  if (sequence !== refreshSequence) return;
  state = next;
  view = next;
  const available = new Set(next.assets.map(keyOf));
  for (const key of selected) if (!available.has(key)) selected.delete(key);
  discardCards();
  // The cached nodes are gone, so the next gallery render must rebuild its
  // mounted window even if the filter signature happens to match.
  gallerySignature = "";
  clearError("page-error");
  renderWorkspace();
}
function showDialog(id, focus) {
  const dialog = $(id);
  if (dialog.open) return;
  focusOrigins.set(dialog, document.activeElement);
  dialog.showModal();
  if (focus) $(focus).focus();
}
function hideDialog(dialog) {
  if (busy || (dialog.id === "settings-dialog" && settings.saving)) return;
  dialog.close();
}
// Desktop keeps the user's layout. Narrow windows use a transient drawer.
let sidebarCollapsed = false;
let drawerOpen = false;
let drawerMode = false;

function syncNavigation() {
  const narrow = getComputedStyle(document.body).getPropertyValue("--drawer").trim() === "1";
  if (narrow !== drawerMode) drawerOpen = false;
  drawerMode = narrow;
  const expanded = narrow ? drawerOpen : !sidebarCollapsed;
  const toggle = $("toggle-nav");
  const label = expanded ? "收起侧栏" : "展开侧栏";
  if (!expanded && $("sidebar").contains(document.activeElement)) toggle.focus();
  $("sidebar").hidden = !expanded;
  toggle.setAttribute("aria-expanded", String(expanded));
  toggle.setAttribute("aria-label", label);
  toggle.title = `${label} (Ctrl+B)`;
}
function toggleNavigation() {
  if (drawerMode) drawerOpen = !drawerOpen;
  else sidebarCollapsed = !sidebarCollapsed;
  syncNavigation();
}
function closeNavigation() {
  hideCursorHint();
  if (!drawerOpen) return;
  drawerOpen = false;
  syncNavigation();
}
function resetFilters() {
  filters.query = filters.namespace = filters.collection = filters.tag = filters.directory = filters.source = "";
  $("search").value = "";
  $("namespace-filter").value = "";
  $("directory-filter").value = "";
  if ($("source-filter")) $("source-filter").value = "";
  renderWorkspace();
}
function firstUsableMember() {
  return view?.members.find((member) => member.location && member.initialized && !member.error)
    || view?.members.find((member) => member.location)
    || null;
}
function ready() {
  if (!view) {
    toast("请等待图库读取完成。");
    return false;
  }
  if (!firstUsableMember()) {
    openRepository();
    return false;
  }
  return true;
}
function updateActions() {
  if (!view) return;
  const member = firstUsableMember();
  const initialized = view.members.some((entry) => entry.initialized);
  $("sync").disabled = busy || !member;
  $("verify").disabled = busy || !initialized;
  $("reindex").disabled = busy || !initialized;
  $("open-import").disabled = busy;
  $("import-submit").disabled = busy || !initialized;
  $("open-upload").disabled = busy;
  $("open-publish").hidden = !view.changes.length && !view.members.some((entry) => entry.publication);
  $("open-publish").disabled = busy || $("open-publish").hidden;
  $("open-upload").hidden = !initialized;
  $("sync").hidden = !member;
  $("setup-action").disabled = busy;
  $("upload-submit").disabled = busy || readingFiles || !uploadFiles.length || !initialized;
  $("upload-paste").disabled = busy || readingFiles;
  $("upload-files").disabled = busy || readingFiles;
  $("commit-submit").disabled =
    busy || !(view.changes.length || view.members.some((entry) => entry.publication));
  $("reset-staged").disabled =
    busy || !(view.changes.length || view.members.some((entry) => entry.publication));
  $("retry-operation").hidden = busy || !operationRetry?.failed.length;
  $("retry-pending").hidden = busy || !operationRetry?.failed.length;
  $("remove-selected").disabled = busy || !selected.size;
  const cloudflare = cloudflareEnabledMembers();
  const cloudflareSync = $("cloudflare-sync-all");
  if (cloudflareSync) {
    cloudflareSync.hidden = !cloudflare.length;
    cloudflareSync.disabled = busy || !cloudflare.length;
  }
  // setBusy(false) re-enables every dialog button; eligibility must be
  // recomputed here so a pending/failed Cloudflare receipt never leaves copy
  // enabled just because the busy state ended.
  updateDeliveryControls();
  syncSettingsControls();
  syncLocalCopyControls();
}
function renderAbout() {
  const version = view?.version || "dev";
  const commit = view?.commit && view.commit !== "unknown" ? ` · ${view.commit.slice(0, 7)}` : "";
  $("about-version").textContent = `${version}${commit}`;
}
function renderWorkspace() {
  const { assets, changes, members } = view;
  $("nav-total").textContent = assets.length;
  $("nav-pending").textContent = changes.length;
  renderAbout();
  const library = view.kind === "library";
  const primary = members.find((entry) => entry.location) || members[0];
  const repoDetail = library
    ? `${members.length} 个仓库 · 独立暂存与发布`
    : !primary?.location
      ? "连接仓库后，图片就归档在这里。"
      : `${primary.location.backend === "github" ? (primary.location.private ? "GitHub 私有仓库" : "GitHub 公开仓库") : "本地 Git 仓库"}，分支 ${primary.location.branch}`;
  $("repo-name").textContent = library
    ? view.library?.name || "统一图库"
    : !primary?.location
      ? "尚未连接"
      : memberName(primary.id);
  $("open-repo").title = `连接 / 切换仓库\n${repoDetail}${primary?.location?.path ? `\n${primary.location.path}` : ""}`;
  $("repo-dot").classList.toggle("connected", members.some((entry) => entry.location));
  if (library) {
    const heads = members.filter((entry) => entry.head);
    $("head-indicator").textContent = heads.length
      ? `${heads.length} / ${members.length} 个仓库已初始化 · ${changes.length} 项待发布修改`
      : "成员尚未初始化";
    $("head-indicator").title = members
      .map((entry) => `${memberName(entry.id)}: ${entry.head || "未初始化"}${entry.error ? ` (${entry.error})` : ""}`)
      .join("\n");
  } else {
    $("head-indicator").textContent = primary?.head
      ? `HEAD ${primary.head.slice(0, 8)}，${changes.length ? "有修改待发布" : "没有待发布修改"}`
      : "尚未连接仓库";
    $("head-indicator").title = primary?.head || "";
  }
  authConfigured = Boolean(view.auth.configured);
  // The repository dialog owns this line while open; a background state refresh
  // must not replace a specific identity/source with the generic summary.
  if (!$("repo-dialog")?.open)
    $("auth-status").textContent = authConfigured
      ? "服务端已有 GitHub 凭据，可读取登录与仓库列表"
      : "尚未登录 GitHub；可在连接窗口点击「在浏览器登录 GitHub」";
  const readable = members.find((entry) => entry.local_read?.available);
  $("local-read-status").textContent = readable
    ? `本地读图副本可用：${readable.local_read.path}`
    : "本地读图副本尚不可用。图片是否可读取决于仓库后端；同步后可再次检查。";
  $("local-read-status").title = readable?.local_read?.path || "";
  renderMemberStatus();
  const namespaces = [
    ...new Set(assets.map(({ asset }) => asset.namespace)),
  ].sort();
  $("namespace-filter").replaceChildren(
    new Option("全部命名空间", ""),
    ...namespaces.map((name) => new Option(name, name)),
  );
  if (!namespaces.includes(filters.namespace)) filters.namespace = "";
  $("namespace-filter").value = filters.namespace;
  $("namespace-filter").parentElement.hidden = namespaces.length < 2 && !filters.namespace;
  const directories = new Set();
  for (const { asset } of assets) {
    const parts = assetPath(asset).split("/");
    parts.pop();
    if (!parts.length) directories.add(".");
    for (let i = 1; i <= parts.length; i++)
      directories.add(parts.slice(0, i).join("/"));
  }
  const orderedDirectories = [...directories].sort((a, b) => a.localeCompare(b, "zh-CN"));
  $("directory-filter").replaceChildren(
    new Option("全部路径目录", ""),
    ...orderedDirectories.map((path) => new Option(path === "." ? "仓库根目录" : `${path}/`, path)),
  );
  if (!directories.has(filters.directory)) filters.directory = "";
  $("directory-filter").value = filters.directory;
  $("directory-filter").parentElement.hidden = directories.size < 2 && !filters.directory;
  // The source filter only exists when one page truly holds several repositories.
  const sources = [...new Set(assets.map((entry) => entry.workspace))];
  if ($("source-filter")) {
    $("source-filter-field").hidden = sources.length < 2;
    $("source-filter").replaceChildren(
      new Option("全部来源仓库", ""),
      ...sources.map((id) => new Option(memberName(id), id)),
    );
    if (!sources.includes(filters.source)) filters.source = "";
    $("source-filter").value = filters.source;
  }
  const ready = members.some((entry) => entry.location && entry.initialized);
  $("setup-banner").hidden = ready;
  document.querySelector(".gallery-section").hidden = !ready && !assets.length;
  document.querySelector(".gallery-toolbar").hidden = !assets.length;
  document.querySelector(".gallery-footer").hidden = !assets.length;
  if (!members.some((entry) => entry.location)) {
    $("setup-title").textContent = "选择图片的存放位置";
    $("setup-description").textContent =
      "连接已有的 GitHub 或本地 Git 仓库。选图后先在本机暂存，确认发布才写入仓库。";
    $("setup-action").textContent = "连接仓库";
  } else if (members.some((entry) => entry.location && !entry.initialized && !entry.error)) {
    $("setup-title").textContent = "仓库已连接，还没有初始化";
    $("setup-description").textContent =
      "已有 TOUKO 图库请点「同步」。首次使用请初始化，之后可从「仓库工具」导入 PicGo 图片。空 GitHub 仓库请先创建 README。";
    $("setup-action").textContent = "初始化 TOUKO";
  } else if (!ready) {
    $("setup-banner").hidden = true;
    document.querySelector(".gallery-section").hidden = false;
  }
  renderFilters();
  renderGallery();
  if ($("pending-progress-area").hidden) renderPending();
  renderLocalPaths();
  updateActions();
}
function renderMemberStatus() {
  const target = $("member-status");
  if (!target) return;
  target.replaceChildren();
  const problems = view.members.filter((member) => member.error);
  target.hidden = view.kind !== "library" || !problems.length;
  if (target.hidden) return;
  for (const member of problems) {
    const row = element("div", "member-status-row");
    row.append(
      element("strong", "", memberName(member.id)),
      element("span", "muted", member.error || "该成员当前不可读"),
    );
    target.append(row);
  }
}

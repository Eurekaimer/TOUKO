const settings = {
  memberID: "",
  formMemberID: "",
  loadToken: 0,
  loading: false,
  ready: false,
  saving: false,
  // Only used to avoid re-posting an unchanged autofilled pair. Kept in memory
  // for the dialog lifetime; nothing is written to storage or logs.
  loadedAccessKeyID: "",
  loadedSecretAccessKey: "",
};
// The local working-copy section is independent of the Cloudflare form: it
// reports every member's path and can move only the selected GitHub member.
const localCopy = {
  custom: false,
  token: 0,
};
let hashRequest = 0;
const cloudflareFieldIDs = [
  "cloudflare-enabled",
  "cloudflare-endpoint",
  "cloudflare-bucket",
  "cloudflare-public-base-url",
  "cloudflare-access-key-id",
  "cloudflare-secret-access-key",
];
const cloudflareSecretFields = [
  {
    input: "cloudflare-access-key-id",
    toggle: "cloudflare-access-key-id-toggle",
    label: "Access Key ID",
  },
  {
    input: "cloudflare-secret-access-key",
    toggle: "cloudflare-secret-access-key-toggle",
    label: "Secret Access Key",
  },
];
function setSecretVisibility(field, visible) {
  const input = $(field.input);
  const toggle = $(field.toggle);
  input.type = visible ? "text" : "password";
  toggle.setAttribute("aria-pressed", String(visible));
  toggle.setAttribute("aria-label", `${visible ? "隐藏" : "显示"} ${field.label}`);
  toggle.textContent = visible ? "隐藏" : "显示";
}
function resetSecretVisibility() {
  for (const field of cloudflareSecretFields) setSecretVisibility(field, false);
}
function settingsMembers() {
  return (view?.members || []).filter(
    (member) => member.location?.backend === "github",
  );
}
function currentSettingsMember() {
  return memberByID(settings.memberID) || settingsMembers()[0] || null;
}
function localCopyMember() {
  const member = currentSettingsMember();
  return member?.location?.backend === "github" ? member : null;
}
// writeClipboard prefers the desktop runtime, then the browser clipboard. It
// throws so callers can offer an honest manual fallback instead of claiming a
// copy that did not happen.
async function writeClipboard(text) {
  const bridge = desktop?.clipboard;
  if (bridge) return bridge.WriteText(text);
  if (navigator.clipboard?.writeText) return navigator.clipboard.writeText(text);
  throw new Error("当前环境不支持写入剪贴板");
}
function renderLocalPaths() {
  const target = $("local-copy-paths");
  if (!target) return;
  const members = (view?.members || []).filter((member) => member.location);
  $("local-copy-empty").hidden = members.length > 0;
  target.replaceChildren();
  for (const member of members) {
    const name = memberName(member.id);
    const path = member.local_read?.path || "";
    const row = element("div", "local-copy-row");
    const input = element("input", "local-copy-path");
    input.type = "text";
    input.readOnly = true;
    input.spellcheck = false;
    input.value = path;
    input.placeholder = "尚未创建";
    input.setAttribute("aria-label", `${name} 的本地读图副本路径`);
    const copy = button("复制", "text-button local-copy-button", async () => {
      if (!path) return;
      try {
        await writeClipboard(path);
        toast("路径已复制");
      } catch {
        // Selecting the visible path is the honest fallback: no copy is claimed.
        input.focus();
        input.select();
        toast("无法复制路径，请手动选择");
      }
    });
    copy.disabled = !path;
    row.append(element("span", "local-copy-name", name), input, copy);
    if (!path) {
      row.append(element("small", "local-copy-note", "尚未创建，同步后生成。"));
    } else if (member.location.backend === "localgit" && member.local_read?.available === false) {
      row.append(element("small", "local-copy-note", "原路径当前不可用。"));
    } else if (member.local_read?.available === false) {
      row.append(element("small", "local-copy-note", "副本尚未创建，同步后生成。"));
    }
    target.append(row);
  }
  syncLocalCopyControls();
}
function syncLocalCopyControls() {
  const section = $("local-copy-move");
  if (!section) return;
  const member = localCopyMember();
  section.hidden = !member;
  if (!member) return;
  const destination = $("local-copy-destination").value.trim();
  $("local-copy-destination").disabled = busy;
  $("local-copy-move-button").disabled = busy || !destination;
  $("local-copy-reset").disabled = busy || !localCopy.custom;
}
async function loadLocalCopy() {
  const member = localCopyMember();
  const token = ++localCopy.token;
  localCopy.custom = false;
  if (!member) {
    $("local-copy-status").textContent = "";
    syncLocalCopyControls();
    return;
  }
  try {
    const info = await apiMember(member, "clone");
    if (token !== localCopy.token || localCopyMember()?.id !== member.id) return;
    localCopy.custom = !!info.custom;
    $("local-copy-destination").placeholder = info.default_path || "/path/to/clone";
    $("local-copy-status").textContent = info.available
      ? info.custom
        ? `当前使用自定义位置：${info.path}`
        : `当前使用默认位置：${info.path}`
      : info.custom
        ? `自定义位置 ${info.path} 尚未创建；同步后生成。`
        : `默认位置 ${info.path} 尚未创建；同步后生成。`;
  } catch {
    if (token !== localCopy.token) return;
    $("local-copy-status").textContent = "无法读取副本位置；请关闭设置后重试。";
  }
  syncLocalCopyControls();
}
async function moveLocalCopy(reset) {
  const member = localCopyMember();
  if (!member || busy) return;
  const destination = reset ? "" : $("local-copy-destination").value.trim();
  if (!reset && !destination) {
    showError("local-copy-error", new Error("请填写绝对路径。"));
    return;
  }
  clearError("local-copy-error");
  // The server validates the absolute path and refuses a non-empty destination;
  // the UI never pre-empts that with a weaker guess about path syntax.
  const result = await mutate(
    () => apiMember(member, "clone", { path: destination }),
    "local-copy-error",
    reset ? "已恢复默认副本位置" : "副本已迁移",
  );
  if (!result) return;
  if (result.warning) toast(result.warning);
  $("local-copy-destination").value = "";
  renderLocalPaths();
  await loadLocalCopy();
}
function clearCloudflareSecrets() {
  $("cloudflare-access-key-id").value = "";
  $("cloudflare-secret-access-key").value = "";
  settings.loadedAccessKeyID = "";
  settings.loadedSecretAccessKey = "";
  resetSecretVisibility();
}
function cloudflareFormMatches(member) {
  return !!member && settings.ready && settings.formMemberID === member.id;
}
function syncSettingsControls() {
  const member = currentSettingsMember();
  const locked =
    busy || settings.saving || settings.loading || !cloudflareFormMatches(member);
  for (const id of cloudflareFieldIDs) {
    const field = $(id);
    if (field) field.disabled = locked;
  }
  for (const field of cloudflareSecretFields) {
    $(field.toggle).disabled = locked;
  }
  const select = $("settings-member");
  if (select)
    select.disabled = busy || settings.saving || settingsMembers().length < 2;
  const save = $("cloudflare-save");
  if (save) save.disabled = locked;
}
function fillSettingsMembers() {
  const members = settingsMembers();
  const select = $("settings-member");
  const previous = settings.memberID;
  const next = members.some((member) => member.id === previous)
    ? previous
    : members[0]?.id || "";
  select.replaceChildren(
    ...members.map(
      (member) =>
        new Option(
          `${memberName(member.id)}${member.location.private ? "（私有）" : "（公开）"}`,
          member.id,
        ),
    ),
  );
  select.value = next;
  settings.memberID = next;
  $("settings-member-field").hidden = !members.length;
  $("settings-no-repo").hidden = !!members.length;
  syncSettingsControls();
}
function updatePrivateWarning() {
  const warning = $("cloudflare-private-warning");
  warning.hidden = !currentSettingsMember()?.location?.private;
}
function clearCloudflareForm(message = "尚未读取凭据状态。") {
  $("cloudflare-enabled").checked = false;
  $("cloudflare-endpoint").value = "";
  $("cloudflare-bucket").value = "";
  $("cloudflare-public-base-url").value = "";
  clearCloudflareSecrets();
  $("cloudflare-credentials-status").textContent = message;
  $("cloudflare-credentials-status").classList.remove("saved");
  settings.formMemberID = "";
  settings.ready = false;
}
function fillCloudflareForm(config) {
  const value = config && typeof config === "object" ? config : {};
  $("cloudflare-enabled").checked = !!value.enabled;
  $("cloudflare-endpoint").value = value.endpoint || "";
  $("cloudflare-bucket").value = value.bucket || "";
  $("cloudflare-public-base-url").value = value.public_base_url || "";
  clearCloudflareSecrets();
  $("cloudflare-credentials-status").classList.remove("saved");
}
// fillCloudflareCredentials copies the pair returned by the member-scoped
// credentials endpoint into the password fields. The response is validated
// strictly so a partial pair is never displayed; values stay in memory only.
function fillCloudflareCredentials(payload) {
  const value = payload && typeof payload === "object" ? payload : {};
  const accessKeyID =
    typeof value.access_key_id === "string" ? value.access_key_id : "";
  const secretAccessKey =
    typeof value.secret_access_key === "string" ? value.secret_access_key : "";
  const source =
    value.source === "saved" || value.source === "environment"
      ? value.source
      : "none";
  const status = $("cloudflare-credentials-status");
  status.classList.remove("saved");
  const complete = !!accessKeyID && !!secretAccessKey;
  const empty = !accessKeyID && !secretAccessKey;
  const valid = source === "none" ? empty : complete;
  if (!valid) {
    clearCloudflareSecrets();
    status.textContent = "无法读取已保存的凭据；两个字段留空将保留现有配置。";
    return false;
  }
  $("cloudflare-access-key-id").value = accessKeyID;
  $("cloudflare-secret-access-key").value = secretAccessKey;
  settings.loadedAccessKeyID = accessKeyID;
  settings.loadedSecretAccessKey = secretAccessKey;
  if (source === "saved") {
    status.textContent =
      "已填入本机保存的凭据（默认隐藏）。两个字段留空保存会保留现有配置。";
  } else if (source === "environment") {
    status.textContent =
      "当前凭据来自环境变量（默认隐藏）。两个字段留空保存不会改动环境变量。";
  } else {
    status.textContent =
      "尚未配置凭据；填写 Access Key ID 与 Secret Access Key 后保存。";
    return true;
  }
  status.classList.add("saved");
  return true;
}
async function loadCloudflareSettings() {
  const member = currentSettingsMember();
  const token = ++settings.loadToken;
  // A new target must never inherit fields from the previous member. Clear the
  // form synchronously, before the request can race a save click.
  settings.loading = true;
  clearCloudflareForm("正在读取本机凭据状态…");
  clearError("settings-error");
  updatePrivateWarning();
  syncSettingsControls();
  $("cloudflare-settings-status").textContent = "";
  if (!member) {
    settings.loading = false;
    $("cloudflare-credentials-status").textContent =
      "没有可配置的 GitHub 仓库成员。";
    syncSettingsControls();
    return;
  }
  $("cloudflare-settings-status").textContent = "正在读取本机配置…";
  try {
    const config = await apiMember(member, "cloudflare/config");
    if (token !== settings.loadToken) return;
    // The config response is secret-free by contract. The pair is read with a
    // second, member-scoped POST so both requests share one stale-load token.
    fillCloudflareForm(config);
    $("cloudflare-credentials-status").textContent = "正在读取已保存的凭据…";
    try {
      const credentials = await apiMember(member, "cloudflare/credentials", {});
      if (token !== settings.loadToken) return;
      if (!fillCloudflareCredentials(credentials))
        showError("settings-error", new Error("本地服务返回了无效的凭据响应。"));
    } catch (error) {
      if (token !== settings.loadToken) return;
      // Never leave values from a previous member or an older load behind.
      clearCloudflareSecrets();
      $("cloudflare-credentials-status").textContent = config?.credentials_configured
        ? "已配置凭据，但无法读取；两个字段留空将保留现有配置。"
        : "无法读取凭据状态；两个字段留空将保留现有配置。";
      showError("settings-error", networkError(error));
    }
    if (token !== settings.loadToken) return;
    settings.formMemberID = member.id;
    settings.ready = true;
    $("cloudflare-settings-status").textContent = config?.enabled
      ? "已启用；已有图片需运行「同步 Cloudflare」。"
      : "当前未启用。";
  } catch (error) {
    if (token !== settings.loadToken) return;
    clearCloudflareForm("无法读取凭据状态。");
    $("cloudflare-settings-status").textContent =
      "读取失败；保存已禁用，请关闭设置后重试。";
    showError("settings-error", networkError(error));
  } finally {
    if (token === settings.loadToken) {
      settings.loading = false;
      syncSettingsControls();
    }
  }
}
async function loadHashSettings({ enabled, duplicates = false } = {}) {
  const request = ++hashRequest;
  const members = (view?.members || []).filter((member) => member.location && !member.error);
  const toggle = $("hash-cache-enabled");
  const check = $("hash-cache-check");
  const status = $("hash-cache-status");
  const list = $("hash-cache-results");
  toggle.disabled = check.disabled = true;
  if (!members.length) {
    status.textContent = "尚未连接仓库。";
    list.replaceChildren();
    return;
  }
  try {
    if (enabled !== undefined) {
      await apiMember(members[0], "hash-cache", { enabled });
      if (enabled) await Promise.all(members.slice(1).map((member) => apiMember(member, "hash-cache", {})));
    }
    const reports = await Promise.all(members.map((member) => apiMember(member, "hash-cache")));
    if (request !== hashRequest || !$("settings-dialog").open) return;
    toggle.checked = reports[0].enabled;
    toggle.disabled = busy;
    check.disabled = busy || !toggle.checked;
    list.replaceChildren();
    if (!toggle.checked) {
      status.textContent = "未开启。上传和预览不会为查重读取图片字节。";
      return;
    }
    const cached = reports.reduce((count, report) => count + (report.assets?.length || 0), 0);
    const total = reports.reduce((count, report) => count + report.total, 0);
    const running = reports.some((report) => report.running);
    const error = reports.find((report) => report.error)?.error;
    status.textContent = error || `已归档 ${cached} / ${total} 张。` +
      (running ? " 正在后台计算。" : cached < total ? " 缺少本地字节；同步后再查。" : "");
    if (duplicates) {
      const groups = new Map();
      reports.forEach((report, i) => {
        for (const asset of report.assets || []) {
          const name = asset.title || asset.id;
          const group = groups.get(asset.hash) || [];
          group.push(members.length === 1 ? name : `${memberName(members[i].id)} · ${name}`);
          groups.set(asset.hash, group);
        }
      });
      for (const group of groups.values()) {
        if (group.length > 1) list.append(element("li", "", `${group.length} 张相同：${group.join("、")}`));
      }
      if (!list.childElementCount) list.append(element("li", "", "已归档图片中未发现重复。"));
    }
    if (running) setTimeout(() => {
      if (request === hashRequest && $("settings-dialog").open) void loadHashSettings({ duplicates });
    }, 600);
  } catch (error) {
    if (request !== hashRequest) return;
    toggle.disabled = busy;
    check.disabled = !toggle.checked || busy;
    status.textContent = networkError(error).message;
  }
}
function openSettings() {
  if (!view) {
    toast("请等待图库读取完成。");
    return;
  }
  const previewMember = currentKey ? memberForAsset(viewForKey(currentKey)) : null;
  settings.memberID =
    previewMember?.location?.backend === "github" ? previewMember.id : "";
  settings.formMemberID = "";
  settings.ready = false;
  settings.loading = false;
  clearCloudflareSecrets();
  clearError("settings-error");
  $("cloudflare-settings-status").textContent = "";
  fillSettingsMembers();
  renderLocalPaths();
  closeNavigation();
  selectSettingsSection("appearance");
  showDialog("settings-dialog", "ui-scale");
  void loadCloudflareSettings();
  void loadLocalCopy();
  void loadHashSettings();
}
async function saveCloudflareSettings(event) {
  event.preventDefault();
  if (busy || settings.saving || settings.loading) return;
  const member = currentSettingsMember();
  if (!member) {
    showError(
      "settings-error",
      new Error("当前没有可保存的 GitHub 仓库成员。"),
    );
    return;
  }
  // Fields are only valid for the member whose GET completed. A member switch
  // clears readiness synchronously, so an older form can never post to it.
  if (!cloudflareFormMatches(member)) {
    showError(
      "settings-error",
      new Error("配置尚未读取完成；请等待读取成功后再保存。"),
    );
    return;
  }
  const enabled = $("cloudflare-enabled").checked;
  const endpoint = $("cloudflare-endpoint").value.trim();
  const bucket = $("cloudflare-bucket").value.trim();
  const publicBaseURL = $("cloudflare-public-base-url").value.trim();
  if (enabled && (!endpoint || !bucket || !publicBaseURL)) {
    showError(
      "settings-error",
      new Error("启用 Cloudflare 时必须填写 Endpoint、Bucket 与公开访问地址。"),
    );
    return;
  }
  const accessKeyID = $("cloudflare-access-key-id").value.trim();
  const secretAccessKey = $("cloudflare-secret-access-key").value.trim();
  if (!!accessKeyID !== !!secretAccessKey) {
    showError(
      "settings-error",
      new Error(
        "Access Key ID 与 Secret Access Key 必须同时填写，或同时留空以保留已保存的凭据。",
      ),
    );
    return;
  }
  // The fields are filled from the authoritative read. Posting an unchanged
  // pair would persist environment-provided credentials or rewrite the saved
  // file for a config-only edit, so send the documented empty pair instead.
  const unchangedPair =
    accessKeyID === settings.loadedAccessKeyID &&
    secretAccessKey === settings.loadedSecretAccessKey;
  clearError("settings-error");
  settings.saving = true;
  syncSettingsControls();
  $("cloudflare-settings-status").textContent = "正在保存…";
  try {
    await apiMember(member, "cloudflare/config", {
      enabled,
      endpoint,
      bucket,
      public_base_url: publicBaseURL,
      access_key_id: unchangedPair ? "" : accessKeyID,
      secret_access_key: unchangedPair ? "" : secretAccessKey,
    });
  } catch (error) {
    // The request settled, so never leave typed or autofilled secrets in the
    // page, including when the server rejected the configuration.
    clearCloudflareSecrets();
    settings.saving = false;
    syncSettingsControls();
    $("cloudflare-settings-status").textContent = "";
    showError("settings-error", networkError(error));
    return;
  }
  clearCloudflareSecrets();
  // Keep saving=true while state and the saved configuration are re-read so a
  // second save cannot race the refresh.
  let refreshError = null;
  try {
    await refreshState();
  } catch (error) {
    refreshError = error;
  }
  fillSettingsMembers();
  await loadCloudflareSettings();
  settings.saving = false;
  syncSettingsControls();
  $("cloudflare-settings-status").textContent = settings.ready
    ? "已保存到本机。保存不会上传图片；已有图片请运行「同步 Cloudflare」，新提交会自动尝试镜像。"
    : "已保存到本机，但重新读取配置失败；请关闭设置后重试。";
  if (refreshError)
    showError(
      "settings-error",
      new Error(`配置已保存，但刷新图库状态失败：${refreshError.message}`),
    );
}

// Metadata is always text, never interpolated HTML. The only SVG references are
// our own fixed symbols in index.html; uploaded bytes cannot introduce markup.

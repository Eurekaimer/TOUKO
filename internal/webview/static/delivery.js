const cloudflareCodes = {
  credentials_missing: "缺少 R2 凭据",
  configuration_invalid: "配置无效",
  bucket_unavailable: "存储桶不可用",
  access_denied: "没有访问权限",
  not_found: "对象不存在",
  precondition_failed: "对象写入竞争，请重试",
  network: "网络错误",
  timeout: "请求超时",
  canceled: "操作已取消",
  object_conflict: "对象归属冲突",
  mirror_state_invalid: "本地镜像记录损坏",
  mirror_state_write_failed: "镜像记录写入失败",
  source_changed: "GitHub 状态已变化，删除已延后",
  source_unavailable: "无法确认 GitHub 状态",
  hash_mismatch: "内容校验不一致",
  deferred_put_failure: "上传未完成，删除已延后",
  not_published: "尚未提交",
  not_synced: "尚未同步",
  local_repository: "本地仓库不支持 Cloudflare",
};
function cloudflareReason(code) {
  return cloudflareCodes[code] || code || "未知原因";
}
function cloudflareEnabledMembers() {
  return (view?.members || []).filter(
    (member) => member.location?.backend === "github" && member.cloudflare?.enabled,
  );
}
function cloudflareEntryStatus(member, entry) {
  const status = member?.cloudflare;
  if (!status?.enabled || !entry) return null;
  if (!status.configured || status.error_code)
    return {
      state: "failed",
      reason: status.error_code || "configuration_invalid",
      configured: false,
    };
  return status.assets?.[entry.asset.id] ||
    { state: "pending", reason: entry.state === "added" ? "not_published" : "not_synced" };
}
function cloudflareReady(member, entry) {
  const status = cloudflareEntryStatus(member, entry);
  return !!status && status.state === "synced";
}
function cloudflareStatusText(member, status) {
  const cloudflare = member.cloudflare;
  let text;
  if (cloudflare.error_code) {
    const reason = cloudflareReason(cloudflare.error_code);
    if (cloudflare.error_code === "not_published")
      text = `Cloudflare：未同步（${reason}）`;
    else if (cloudflare.error_code === "mirror_state_invalid")
      text = `Cloudflare：同步失败（${reason}）`;
    else text = `Cloudflare：配置不可用（${reason}）`;
  } else if (!cloudflare.configured) {
    text = "Cloudflare：配置不可用（配置无效）";
  } else if (status.state === "synced") {
    text = "Cloudflare：已同步";
  } else if (status.state === "failed") {
    text = `Cloudflare：同步失败（${cloudflareReason(status.reason || "not_synced")}）`;
  } else {
    text = `Cloudflare：未同步（${cloudflareReason(status.reason || "not_synced")}）`;
  }
  if (cloudflare.pending_deletes > 0)
    text += `；另有 ${cloudflare.pending_deletes} 个待删除对象，请运行同步`;
  return text;
}
function cloudflareResultNote(result) {
  if (!result || typeof result !== "object") return "";
  if (result.status === "synced" && !result.failed && !result.pending) return "";
  if (result.status === "dry_run") return "";
  return "GitHub 已发布；Cloudflare 镜像未完成，请单独「同步 Cloudflare」";
}
function cloudflareResultSummary(result) {
  if (!result || typeof result !== "object") return "完成";
  const detail = `上传 ${result.uploaded ?? 0} · 跳过 ${result.skipped ?? 0} · 删除 ${result.deleted ?? 0}`;
  if (result.status === "synced" && !result.failed && !result.pending)
    return `Cloudflare 已同步（${detail}）`;
  if (result.status === "dry_run") return `Cloudflare 预检（${detail}）`;
  const reason = result.error_code ? cloudflareReason(result.error_code) : "";
  const label = result.status === "unavailable" ? "不可用" : "未完成";
  return `Cloudflare ${label}${reason ? `（${reason}）` : ""}；失败 ${result.failed ?? 0}，待处理 ${result.pending ?? 0}`;
}
function cloudflareNeedsRepair() {
  return (view?.members || []).some((member) => {
    const status = member.cloudflare;
    if (!status?.enabled) return false;
    if (!status.configured || status.error_code || status.pending_deletes > 0) return true;
    return Object.values(status.assets || {}).some((asset) => asset.state !== "synced");
  });
}
function deliveryNote(entry, provider) {
  if (provider === "cloudflare")
    return "Cloudflare 链接来自 R2 镜像；只有状态「已同步」且服务端校验通过的图片可以复制。";
  return entry?.state === "added"
    ? "还没发布：这个地址要等提交之后才能访问。"
    : "链接跟随分支；jsDelivr 的缓存传播可能有延迟。";
}
// configureProviders keeps jsDelivr first and default for public GitHub, shows
// Cloudflare only when that member explicitly enabled it, and removes both
// GitHub providers for a private repository whose only public surface is R2.
function configureProviders(member) {
  const select = $("url-provider");
  if (!select) return;
  const location = member?.location;
  const github = location?.backend === "github";
  const publicGitHub = !!github && !location.private;
  const cloudflare = !!github && !!member.cloudflare?.enabled;
  const available = { jsdelivr: publicGitHub, github: publicGitHub, cloudflare };
  for (const option of select.options) {
    const usable = !!available[option.value];
    option.hidden = !usable;
    option.disabled = !usable;
  }
  if (!available[select.value]) {
    select.value = publicGitHub ? "jsdelivr" : cloudflare ? "cloudflare" : "";
  }
}
function updateDeliveryControls() {
  const select = $("url-provider");
  const copyURL = $("copy-url");
  const copyMarkdown = $("copy-markdown");
  if (!select || !copyURL || !copyMarkdown) return;
  const entry = currentKey ? viewForKey(currentKey) : null;
  const member = entry ? memberForAsset(entry) : null;
  const statusHost = $("cloudflare-status");
  const detailSync = $("cloudflare-sync");
  const cloudflareHelp = $("cloudflare-help");
  const deliveryHelp = $("delivery-help");
  if (!member) {
    copyURL.disabled = busy;
    copyMarkdown.disabled = busy;
    if (statusHost) {
      statusHost.hidden = true;
      statusHost.textContent = "";
    }
    if (detailSync) detailSync.hidden = true;
    if (cloudflareHelp) cloudflareHelp.hidden = true;
    return;
  }
  configureProviders(member);
  const publicGitHub = member.location?.backend === "github" && !member.location.private;
  const status = cloudflareEntryStatus(member, entry);
  const selectedCloudflare = select.value === "cloudflare";
  const blocked = selectedCloudflare && !cloudflareReady(member, entry);
  copyURL.disabled = busy || blocked;
  copyMarkdown.disabled = busy || blocked;
  if (deliveryHelp) deliveryHelp.hidden = !publicGitHub;
  if (cloudflareHelp) cloudflareHelp.hidden = !status;
  if (statusHost) {
    statusHost.hidden = !status;
    statusHost.textContent = status ? cloudflareStatusText(member, status) : "";
  }
  if (detailSync) {
    detailSync.hidden = !status;
    detailSync.disabled = busy || !status;
  }
}
async function syncCloudflareMembers(members, options = {}) {
  const targets = (members || []).filter(
    (member) => member?.location?.backend === "github" && member.cloudflare?.enabled,
  );
  if (!targets.length) {
    toast("没有启用 Cloudflare 的 GitHub 仓库成员。");
    return null;
  }
  return runMemberOperation("cloudflare/sync", {
    members: targets,
    run: (member) => apiMember(member, "cloudflare/sync", { dry_run: false }),
    success: options.success || "Cloudflare 同步完成",
    describe: (result) => cloudflareResultSummary(result),
  });
}
// Preview loads and explicit copies share a field. The newest action wins,
// including when the user switches away and back to the same photo or provider.
function beginDeliveryRequest() {
  const sequence = ++deliverySequence;
  const key = currentKey;
  const provider = $("url-provider").value;
  return () => sequence === deliverySequence && currentKey === key &&
    $("url-provider").value === provider && $("preview-dialog").open;
}
function displayDelivery(text, markdown = false) {
  const field = $("delivery-url");
  field.value = text;
  field.hidden = !text;
  field.setAttribute("aria-label", markdown ? "图片 Markdown" : "图片公开链接");
}
async function loadDeliveryURL() {
  const current = beginDeliveryRequest();
  displayDelivery("");
  const entry = viewForKey(currentKey);
  if (!entry || $("delivery-controls").hidden) return;
  const provider = $("url-provider").value;
  $("delivery-note").textContent = deliveryNote(entry, provider);
  if (!provider || (provider === "cloudflare" && !cloudflareReady(memberForAsset(entry), entry))) return;
  try {
    const delivered = await deliveryText(false);
    if (current()) displayDelivery(delivered.text);
  } catch {
    // Leave the field hidden. Explicit copies retry and surface any error.
  }
}
// deliveryText resolves the delivery URL once and returns the exact text plus
// whether it is committed, so every copy path shares the same escaping rules.
async function deliveryText(markdown, key = currentKey) {
  const entry = viewForKey(key);
  if (!entry) throw new Error("图片已不在当前图库，请刷新后重试。");
  const member = memberForAsset(entry);
  if (!member) throw new Error("找不到图片所属的仓库成员。");
  const provider = $("url-provider").value;
  if (!provider) throw new Error("当前仓库没有可用的公开链接。");
  const value = await apiMember(member, `assets/${entry.asset.id}/url?provider=${provider}`);
  const alt = (entry.asset.title || entry.asset.original_name)
    .replace(/[\r\n\u2028\u2029]+/g, " ")
    .replace(/[\\[\]`*_<>]/g, "\\$&");
  const target = value.url.replace(/</g, "%3C").replace(/>/g, "%3E").replace(/[\r\n]/g, "");
  return {
    text: markdown ? `![${alt}](<${target}>)` : value.url,
    committed: value.committed,
  };
}
// copyReference copies one delivery reference. ClipboardItem is created
// synchronously with a promise payload, so the browser still sees the user's
// gesture while the link is requested; the desktop bridge has no such rule.
async function copyReference(markdown, key = currentKey) {
  const bridge = desktop?.clipboard;
  if (bridge) {
    const delivered = await deliveryText(markdown, key);
    await bridge.WriteText(delivered.text);
    return delivered;
  }
  if (window.ClipboardItem && navigator.clipboard?.write) {
    let delivered = null;
    const pending = deliveryText(markdown, key).then((value) => {
      delivered = value;
      return value.text;
    });
    const content = pending.then((text) => new Blob([text], { type: "text/plain" }));
    const [reference, clipboard] = await Promise.allSettled([
      pending,
      (async () => navigator.clipboard.write([
        new ClipboardItem({
          "text/plain": content,
        }),
      ]))(),
      content,
    ]);
    if (reference.status === "rejected") throw reference.reason;
    if (clipboard.status === "rejected") throw clipboard.reason;
    return delivered;
  }
  const delivered = await deliveryText(markdown, key);
  await navigator.clipboard.writeText(delivered.text);
  return delivered;
}
async function copyDelivery(markdown) {
  const current = beginDeliveryRequest();
  clearError("edit-error");
  try {
    const delivered = await copyReference(markdown);
    if (!current()) return;
    displayDelivery(delivered.text, markdown);
    $("delivery-note").textContent = $("url-provider").value === "cloudflare"
      ? "链接来自已同步并经过服务端核对的 R2 对象；自定义域 CDN 缓存可能有延迟。"
      : delivered.committed
        ? "图片已提交。链接跟随分支，CDN 传播可能有延迟。"
        : "还没发布：这个地址要等提交之后才能访问。";
    toast(delivered.committed
      ? `已复制${markdown ? " Markdown" : "图片链接"}`
      : "已复制，但图片还没发布，提交后才能访问。");
  } catch (error) {
    if (!current()) return;
    // A failed request or a rejected clipboard write must never claim success.
    // A Cloudflare URL request re-validates the live R2 object; when that HEAD
    // fails the server downgrades the receipt, so reload the view before
    // leaving the controls enabled. Never substitute another provider's URL.
    if ($("url-provider").value === "cloudflare") {
      displayDelivery("");
      try {
        await refreshState();
      } catch {
        // Keep the original error; the next refresh will retry the state.
      }
      if (!current()) return;
      updateDeliveryControls();
      const entry = viewForKey(currentKey);
      const member = entry ? memberForAsset(entry) : null;
      if (!cloudflareReady(member, entry)) {
        showError("edit-error", error);
        toast("Cloudflare 链接不可用，未复制；请先同步 Cloudflare。");
        return;
      }
    }
    try {
      const delivered = await deliveryText(markdown);
      if (!current()) return;
      displayDelivery(delivered.text, markdown);
      $("delivery-url").focus();
      $("delivery-url").select();
    } catch {
      // Keep the original error: it explains why nothing could be copied.
    }
    if (current()) showError("edit-error", error);
  }
}
// memberOperation runs one action per member in order and reports each result.
// A failing member keeps its own staging and error; successful members stay done.

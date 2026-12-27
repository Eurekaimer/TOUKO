function releaseUploadFiles() {
  uploadFiles.forEach(({ url }) => URL.revokeObjectURL(url));
  uploadFiles = [];
  $("upload-list").replaceChildren();
  clearUploadEstimates();
  $("upload-files").value = "";
  renderUploadFiles();
}
function setUploadFiles(files) {
  if (busy) return;
  clearError("upload-error");
  const limit = view?.kind === "library" ? 20_000_000 : 100_000_000;
  const queued = uploadFiles.reduce((total, { file }) => total + file.size, 0);
  if (
    uploadFiles.length + files.length > 100 ||
    files.some((file) => file.size > limit) ||
    files.reduce((total, file) => total + file.size, queued) > 500_000_000
  ) {
    showError(
      "upload-error",
      view?.kind === "library"
        ? "统一图库一次最多上传 100 张、合计 500 MB，单张不超过 20 MB（jsDelivr 单文件限制）。"
        : "一次最多上传 100 张、合计 500 MB，单张不超过 100 MB。请去掉一些文件再试。",
    );
    return;
  }
  for (const file of files) uploadFiles.push({ file, url: URL.createObjectURL(file) });
  void estimateUploads();
}
function convertibleToWebP(file) {
  return (
    file.type === "image/png" ||
    file.type === "image/jpeg" ||
    /\.(png|jpe?g)$/i.test(file.name)
  );
}
let uploadEstimateController = null;
function clearUploadEstimates() {
  uploadEstimateSequence++;
  if (uploadEstimateController) {
    uploadEstimateController.abort();
    uploadEstimateController = null;
  }
  uploadEstimates = new Map();
}
function webpQuality() {
  const value = Number($("upload-webp-quality").value);
  return Number.isFinite(value) ? Math.max(1, Math.min(100, Math.round(value))) : 85;
}
function estimateTarget() {
  if (!view) return null;
  if (view.kind === "library") {
    return viewPrefix ? { prefix: viewPrefix, csrf: view.csrf } : null;
  }
  return { prefix: viewPrefix, csrf: view.csrf };
}
function savedLabel(estimate) {
  if (estimate.estimated_bytes >= estimate.original_bytes) return "体积不变，保留原图";
  const percent = Math.round((1 - estimate.estimated_bytes / estimate.original_bytes) * 100);
  return `减少 ${percent}%`;
}
async function estimateUploads() {
  const quality = webpQuality();
  const sequence = ++uploadEstimateSequence;
  if (uploadEstimateController) {
    uploadEstimateController.abort();
    uploadEstimateController = null;
  }
  const enabled = $("upload-webp").checked;
  if (!enabled) {
    uploadEstimates = new Map();
    renderUploadFiles();
    return;
  }
  const target = estimateTarget();
  if (!target) {
    renderUploadFiles();
    return;
  }
  const pending = uploadFiles.filter(
    ({ file }) => convertibleToWebP(file) && !uploadEstimates.has(file),
  );
  renderUploadFiles();
  if (!pending.length) return;
  const controller = new AbortController();
  uploadEstimateController = controller;
  let cursor = 0;
  const workers = Math.min(3, pending.length);
  const runWorker = async () => {
    while (cursor < pending.length) {
      if (sequence !== uploadEstimateSequence || controller.signal.aborted) return;
      const { file } = pending[cursor++];
      const data = new FormData();
      data.append("image", file, file.name);
      data.append("quality", String(quality));
      try {
        const response = await fetch(apiURL("webp/estimate", target.prefix), {
          method: "POST",
          headers: { "X-Touko-CSRF": target.csrf },
          body: data,
          signal: controller.signal,
        });
        if (sequence !== uploadEstimateSequence || controller.signal.aborted) return;
        const body = await response.json().catch(() => null);
        if (!response.ok || !body || typeof body.estimated_bytes !== "number") {
          uploadEstimates.set(file, { failed: true });
        } else {
          uploadEstimates.set(file, body);
        }
        renderUploadFiles();
      } catch (err) {
        if (err?.name === "AbortError" || sequence !== uploadEstimateSequence) return;
        uploadEstimates.set(file, { failed: true });
        renderUploadFiles();
      }
    }
  };
  await Promise.all(Array.from({ length: workers }, () => runWorker()));
  if (uploadEstimateController === controller) uploadEstimateController = null;
}
function showUploadImage(index) {
  if (busy || readingFiles) return;
  const count = uploadFiles.length;
  lightboxIndex = (index + count) % count;
  const { file, url } = uploadFiles[lightboxIndex];
  const image = $("lightbox-image");
  const info = $("lightbox-info");
  const summary = `${lightboxIndex + 1} / ${count} · ${bytes(file.size)}`;
  $("lightbox-name").textContent = file.name;
  $("lightbox-prev").disabled = $("lightbox-next").disabled = count === 1;
  info.textContent = summary;
  image.onload = () => {
    info.textContent = `${summary} · ${image.naturalWidth} × ${image.naturalHeight} px`;
  };
  image.onerror = () => { info.textContent = `${summary} · 无法预览图片`; };
  image.src = url;
  showDialog("upload-lightbox");
}
function uploadCard(item) {
  const { file, url } = item;
  const card = element("div", "upload-card");
  const preview = button("", "upload-thumbnail", () => showUploadImage(uploadFiles.indexOf(item)));
  preview.setAttribute("aria-label", `预览 ${file.name}`);
  const image = element("img");
  image.alt = "图片预览";
  image.loading = "lazy";
  image.decoding = "async";
  image.src = url;
  preview.append(image);
  const info = element("div");
  const name = element("strong", "", file.name);
  name.title = file.name;
  info.append(name, element("small"));
  const remove = button("", "icon-button", () => {
    if (busy) return;
    uploadFiles.splice(uploadFiles.indexOf(item), 1);
    URL.revokeObjectURL(url);
    uploadEstimates.delete(file);
    card.remove();
    void estimateUploads();
  });
  remove.append(icon("close"));
  remove.setAttribute("aria-label", `移除上传文件 ${file.name}`);
  card.append(preview, info, remove);
  return card;
}
function renderUploadFiles() {
  const list = $("upload-list");
  const webp = $("upload-webp").checked;
  uploadFiles.forEach((item, index) => {
    const { file } = item;
    // Estimates arrive one at a time. Keep the mounted images and focus intact.
    if (!list.children[index]) list.append(uploadCard(item));
    const meta = list.children[index].querySelector("small");
    meta.textContent = bytes(file.size);
    if (webp && convertibleToWebP(file)) {
      const estimate = uploadEstimates.get(file);
      meta.textContent = !estimate
        ? `${bytes(file.size)} · 正在预估转换后体积…`
        : estimate.failed
          ? `${bytes(file.size)} · 暂无法预估（上传时仍会转换）`
          : `${bytes(file.size)} → 预计 ${bytes(estimate.estimated_bytes)}（${savedLabel(estimate)}）`;
    }
  });
  const originalTotal = uploadFiles.reduce((total, { file }) => total + file.size, 0);
  const convertible = uploadFiles.filter(({ file }) => convertibleToWebP(file));
  const estimatedAll =
    webp &&
    convertible.length > 0 &&
    convertible.every(({ file }) => {
      const e = uploadEstimates.get(file);
      return e && !e.failed && typeof e.estimated_bytes === "number";
    });
  const projected = estimatedAll
    ? uploadFiles.reduce(
        (total, { file }) =>
          total + (uploadEstimates.get(file)?.estimated_bytes ?? file.size),
        0,
      )
    : null;
  $("upload-summary").textContent = uploadFiles.length
    ? `${uploadFiles.length} 张图片，共 ${bytes(originalTotal)}` +
      (projected !== null ? `，转换后预计 ${bytes(projected)}` : "")
    : "尚未选择图片";
  if ($("upload-limit"))
    $("upload-limit").textContent = view?.kind === "library"
      ? "统一图库：单张不超过 20 MB，一次合计不超过 500 MB。图片会按容量自动分配到成员仓库。"
      : "单张不超过 100 MB，一次合计不超过 500 MB。";
  updateActions();
}
function openUpload(files) {
  if (busy || !ready()) return;
  clearError("upload-error");
  $("upload-progress-area").hidden = true;
  if (!$("upload-dialog").open) $("upload-hash").checked = false;
  if ($("upload-results")) {
    $("upload-results").hidden = true;
    $("upload-results").replaceChildren();
  }
  closeNavigation();
  // A non-text control is focused so Ctrl+V pastes an image instead of text.
  $("upload-filename").disabled = $("upload-timestamp").checked;
  showDialog("upload-dialog", "upload-paste");
  if (files) setUploadFiles(files);
}
function uploadFields() {
  const data = new FormData();
  data.append("namespace", $("upload-namespace").value.trim());
  data.append("directory", $("upload-directory").value.trim());
  if (!$("upload-timestamp").checked) data.append("keep_name", "true");
  const filename = $("upload-filename").value.trim();
  if (filename) data.append("filename", filename);
  if ($("upload-hash").checked) data.append("compute_hash", "true");
  if ($("upload-webp").checked) {
    data.append("convert_webp", "true");
    data.append("webp_quality", $("upload-webp-quality").value);
  }
  return data;
}
function uploadRequest(data, sequence) {
  $("upload-progress-area").hidden = false;
  $("upload-progress").value = 0;
  return new Promise((resolve, reject) => {
    const request = new XMLHttpRequest();
    const started = Date.now();
    let phase = "正在向本机发送文件";
    let finished = false;
    const showProgress = () => {
      if (sequence === uploadSequence)
        $("upload-progress-text").textContent = `${phase}（已用 ${Math.floor((Date.now() - started) / 1000)} 秒）`;
    };
    request.open("POST", apiURL("upload", view.kind === "library" ? viewPrefix : `/w/${firstUsableMember().id}`));
    request.setRequestHeader("X-Touko-CSRF", view.csrf);
    const timer = setInterval(showProgress, 1000);
    const stopTimer = () => clearInterval(timer);
    showProgress();
    request.upload.onprogress = ({ lengthComputable, loaded, total }) => {
      if (sequence !== uploadSequence || !lengthComputable) return;
      $("upload-progress").value = Math.round((loaded / total) * 100);
      phase = `上传至本机 ${Math.round((loaded / total) * 100)}%`;
      showProgress();
    };
    request.upload.onload = () => {
      if (finished || sequence !== uploadSequence) return;
      // The browser has finished sending bytes, not the capacity check.
      $("upload-progress").removeAttribute("value");
      phase = view.kind === "library"
        ? "文件已送到本机，正在校验图片和检查成员仓库容量"
        : "文件已送到本机，正在校验图片并保存";
      showProgress();
    };
    request.onload = () => {
      finished = true;
      stopTimer();
      let body;
      try {
        body = JSON.parse(request.responseText);
      } catch {
        reject(new Error("本地服务响应无效，请检查终端后刷新确认。"));
        return;
      }
      if ((request.status >= 200 && request.status < 300) || request.status === 207) {
        if (request.getResponseHeader("X-Touko-Log-Error") === "1")
          toast("部分结果未能写入本机失败日志，请检查工作区目录权限。");
        $("upload-progress-text").textContent = "本机处理完成，正在刷新图库状态…";
        resolve(body);
      } else reject(responseError(body, request.status, request.getResponseHeader("X-Touko-Log-Error") === "1"));
    };
    request.onerror = () => {
      stopTimer();
      reject(new Error("连接中断，请刷新确认暂存状态后再继续。请先刷新核对暂存，不要自动重发整批。"));
    };
    request.onabort = () => {
      stopTimer();
      reject(new Error("上传已取消，请刷新确认当前状态。"));
    };
    try {
      request.send(data);
    } catch (error) {
      stopTimer();
      reject(error);
    }
  });
}
function upload() {
  const files = uploadFiles.map(({ file }) => file);
  const data = uploadFields();
  files.forEach((file) => data.append("files", file, file.name));
  const sequence = ++uploadSequence;
  return uploadRequest(data, sequence).then((body) => {
    if (sequence !== uploadSequence) return body;
    if (view.kind !== "library") return body;
    // A library answers per input index: keep only the inputs that failed, so a
    // retry never re-sends images that are already staged.
    const failedIndexes = new Set((body.failed || []).map((item) => item.index));
    const failed = body.failed || [];
    const results = body.results || [];
    if ($("upload-results")) {
      $("upload-results").hidden = !failed.length;
      $("upload-results").replaceChildren();
      for (const row of results) {
        const item = element("div", "member-result ok");
        item.append(
          element("strong", "", `${files[row.index]?.name || row.index}`),
          element("span", "muted", `→ ${memberName(row.workspace)}`),
        );
        $("upload-results").append(item);
      }
      for (const row of failed) {
        const item = element("div", "member-result error");
        item.append(
          element("strong", "", `${files[row.index]?.name || row.index}`),
          element("span", "muted", row.message || row.code),
        );
        $("upload-results").append(item);
      }
    }
    if (failedIndexes.size) {
      uploadFiles = uploadFiles.filter(({ file, url }, index) => {
        if (failedIndexes.has(index)) return true;
        URL.revokeObjectURL(url);
        uploadEstimates.delete(file);
        return false;
      });
      $("upload-list").replaceChildren();
      renderUploadFiles();
      return body;
    }
    return body;
  });
}
// MyGo injects one runtime, not a global object per service.
async function desktopBridge() {
  const runtime = window.mygo;
  if (typeof runtime?.call !== "function") return null;
  const call = runtime.call.bind(runtime);
  const capabilities = await call("DesktopShell.Capabilities");
  if (!capabilities.desktop) return null;
  return {
    externalOpen: capabilities.externalOpen,
    OpenURL: (url) => call("DesktopShell.OpenURL", url),
    dialog: capabilities.nativeDialog && {
      read: () => call("DesktopDialog.PickImages"),
      release: (token) => call("DesktopDialog.Release", token),
    },
    clipboard: capabilities.clipboard && {
      read: () => call("DesktopClipboard.Read"),
      release: (token) => call("DesktopClipboard.Release", token),
      WriteText: (text) => call("DesktopClipboard.WriteText", text),
    },
  };
}
async function desktopFiles(source) {
  const batch = await source.read();
  try {
    const files = [];
    for (const entry of batch.files || []) {
      const response = await fetch(entry.url);
      if (!response.ok) throw new Error(`图片读取失败（HTTP ${response.status}）`);
      const blob = await response.blob();
      files.push(new File([blob], entry.name, { type: entry.type || blob.type }));
    }
    return files;
  } finally {
    await source.release(batch.token);
  }
}
function supportedClipboardType(type) {
  return ["image/png", "image/jpeg", "image/gif", "image/webp"].includes(type);
}
async function browserClipboardFiles() {
  if (!navigator.clipboard?.read)
    throw new Error("此浏览器不支持读取剪贴板图片。请使用「选择文件」、拖放，或在桌面版中粘贴。");
  const items = await navigator.clipboard.read();
  const files = [];
  for (const item of items) {
    const type = item.types.find(supportedClipboardType);
    if (!type) continue;
    const blob = await item.getType(type);
    const extension = type === "image/jpeg" ? "jpg" : type.slice(6);
    files.push(new File([blob], `clipboard.${extension}`, { type }));
  }
  return files;
}
async function readUploadFiles(source = desktop?.clipboard) {
  if (busy || readingFiles || !ready()) return;
  clearError("upload-error");
  readingFiles = true;
  updateActions();
  const sequence = uploadSequence;
  try {
    const files = source ? await desktopFiles(source) : await browserClipboardFiles();
    if (sequence !== uploadSequence || !$("upload-dialog").open) return;
    if (files.length) setUploadFiles(files);
    else if (!source || source !== desktop.dialog)
      throw new Error("剪贴板里没有可用的图片或文件。");
  } catch (error) {
    if (sequence === uploadSequence) showError("upload-error", error);
  } finally {
    readingFiles = false;
    updateActions();
  }
}

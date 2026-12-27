function element(tag, className = "", text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}
function icon(name) {
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("class", "icon");
  svg.setAttribute("aria-hidden", "true");
  const use = document.createElementNS(svg.namespaceURI, "use");
  use.setAttribute("href", `#i-${name}`);
  svg.append(use);
  return svg;
}
function button(text, className, action) {
  const node = element("button", className, text);
  node.type = "button";
  node.addEventListener("click", action);
  return node;
}
function bytes(size) {
  if (size < 1000) return `${size} B`;
  if (size < 1_000_000) return `${(size / 1000).toFixed(1)} KB`;
  return `${(size / 1_000_000).toFixed(1)} MB`;
}
function date(value) {
  return new Intl.DateTimeFormat("zh-CN", {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
  }).format(new Date(value));
}
function list(value) {
  return [
    ...new Set(
      value
        .split(/[,，\n]/)
        .map((item) => item.trim())
        .filter(Boolean),
    ),
  ];
}
function showError(id, error) {
  const target = $(id);
  target.textContent = error instanceof Error ? error.message : String(error);
  target.hidden = false;
}
function clearError(id) {
  const target = $(id);
  target.hidden = true;
  target.textContent = "";
}
function toast(message) {
  clearTimeout(toastTimer);
  $("toast").textContent = message;
  $("toast").hidden = false;
  toastTimer = setTimeout(() => {
    $("toast").hidden = true;
  }, 4500);
}
function responseError(data, status, logFailed = false) {
  const code = data?.error?.code;
  let message = data?.error?.message || `请求失败（HTTP ${status}）`;
  if (code === "conflict")
    message +=
      "\n请查看待发布列表：保留修改，或明确丢弃后再同步。同步不会自动覆盖远端。";
  if (code === "busy") message += "\n当前工作区正在处理其他操作，请稍后刷新。";
  if (code === "capacity_full")
    message += "\n请手动连接新的仓库，或先提交/清理已有图片。";
  if (code === "unauthorized")
    message +=
      "\nGitHub 授权缺失、已失效或权限不足。请打开仓库连接窗口，点击「在浏览器登录 GitHub」重新授权；如果正在使用 GITHUB_TOKEN / GH_TOKEN，请检查其仓库权限，或移除该环境变量并重启 TOUKO。";
  if (code === "forbidden")
    message +=
      "\n当前 GitHub 账号无权执行这个操作。可以换一个账号重新授权，或联系仓库管理员授予权限；重新登录本身不会自动获得写权限。";
  if (logFailed) message += "\n无法写入本机失败日志，请检查工作区目录权限。";
  const error = new Error(message);
  // Keep the server code and HTTP status so callers can distinguish a missing
  // login (401) from a real permission failure (403) instead of matching text.
  error.code = code || "";
  error.status = status;
  // A partial Cloudflare sync is a 502 envelope that still carries the
  // structured per-object result; keep it for member summaries without
  // treating the failure as a successful mirror.
  if (data?.cloudflare && typeof data.cloudflare === "object") {
    error.cloudflare = data.cloudflare;
  }
  return error;
}
// A refused connection is not a server error: the window may still be starting,
// or the process may have exited. Say which, instead of Chromium's "failed to
// fetch", which tells the user nothing about what to do next.
function networkError(error) {
  if (error instanceof TypeError) {
    return new Error(
      "无法连接本地 TOUKO 服务。若刚启动，请稍候再刷新；若终端里的进程已退出，请重新打开 TOUKO。",
    );
  }
  return error;
}

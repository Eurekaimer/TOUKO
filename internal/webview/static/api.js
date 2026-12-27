const apiRoot = (path, body) => api(path, body, "");
// The root login endpoints also hand out the root server's CSRF token. Cache
// it so a POST issued from /w/... or /l/... still passes the root's Origin and
// CSRF checks instead of reusing a workspace/member token.
async function ensureRootCSRF() {
  if (rootCSRF) return rootCSRF;
  const value = await fetchLoginStatus();
  if (!value?.csrf)
    throw new Error("本地服务返回的 GitHub 登录状态缺少根 CSRF 令牌；请重启 TOUKO 后重试。");
  rootCSRF = value.csrf;
  return rootCSRF;
}
async function api(path, body, prefix = viewPrefix) {
  const options = { headers: { Accept: "application/json" } };
  if (body !== undefined) {
    options.method = "POST";
    options.headers["Content-Type"] = "application/json";
    options.headers["X-Touko-CSRF"] = prefix === "" ? await ensureRootCSRF() : view.csrf;
    options.body = JSON.stringify(body);
  }
  let response;
  try {
    response = await fetch(apiURL(path, prefix), options);
  } catch (error) {
    throw networkError(error);
  }
  let data;
  try {
    data = await response.json();
  } catch {
    throw new Error(
      `本地服务返回了无效响应（HTTP ${response.status}）。请检查终端。`,
    );
  }
  if (!response.ok) throw responseError(data, response.status, response.headers.get("X-Touko-Log-Error") === "1");
  if (response.headers.get("X-Touko-Log-Error") === "1")
    toast("操作已完成，但无法写入本机失败日志；请检查工作区目录权限。");
  return data;
}
async function readProgressStream(response, onProgress) {
  const reader = response.body?.getReader();
  if (!reader) throw new Error("当前浏览器无法读取操作进度，请刷新后重试。");
  const decoder = new TextDecoder();
  let pending = "";
  let result = null;
  const consume = (line) => {
    if (!line.trim()) return;
    const event = JSON.parse(line);
    if (event.type === "progress") onProgress(event.progress, event);
    if (event.type === "result") result = event;
  };
  for (;;) {
    const { value, done } = await reader.read();
    pending += decoder.decode(value, { stream: !done });
    const lines = pending.split("\n");
    pending = lines.pop();
    for (const line of lines) consume(line);
    if (done) break;
  }
  if (pending.trim()) consume(pending);
  if (!result) throw new Error("连接中断，请刷新确认仓库状态后再重试。");
  return result;
}
// apiMember talks to one owner workspace using that member's own mutation token.
async function apiMember(member, path, body, onProgress) {
  const prefix = `/w/${member.id}`;
  const options = { headers: { Accept: onProgress ? "application/x-ndjson" : "application/json" } };
  if (body !== undefined) {
    options.method = "POST";
    options.headers["Content-Type"] = "application/json";
    options.headers["X-Touko-CSRF"] = member.csrf;
    options.body = JSON.stringify(body);
  }
  let response;
  try {
    response = await fetch(apiURL(path, prefix), options);
  } catch (error) {
    throw networkError(error);
  }
  let data;
  let status = response.status;
  let logFailed = response.headers.get("X-Touko-Log-Error") === "1";
  try {
    if (onProgress && response.headers.get("Content-Type")?.includes("application/x-ndjson")) {
      const result = await readProgressStream(response, onProgress);
      data = result.data;
      status = result.status;
      logFailed = result.log_failed;
    } else {
      data = await response.json();
    }
  } catch (error) {
    if (error instanceof SyntaxError)
      throw new Error(`成员 ${member.id.slice(0, 8)} 返回了无效响应（HTTP ${response.status}）。`);
    throw networkError(error);
  }
  if (status < 200 || status >= 300) throw responseError(data, status, logFailed);
  if (logFailed) toast("操作已完成，但无法写入本机失败日志；请检查工作区目录权限。");
  return data;
}
function beginRepositoryProgress() {
  const node = $("repo-progress");
  const started = Date.now();
  const render = (message) => {
    const seconds = Math.floor((Date.now() - started) / 1000);
    node.textContent = `已用 ${seconds} 秒 · ${message}\n后续：首次同步会下载本地副本并更新索引。\n预计剩余：暂时无法估算。`;
  };
  node.hidden = false;
  render("正在验证仓库并保存连接。");
  const timer = setInterval(() => render("正在验证仓库并保存连接。"), 1000);
  return (ok) => {
    clearInterval(timer);
    render(ok ? "连接已保存。" : "连接未完成，请查看下方错误。");
  };
}
function setBusy(value) {
  busy = value;
  document
    .querySelectorAll(
      "[data-mutation], dialog button, dialog input, dialog textarea, dialog select",
    )
    .forEach((node) => {
      node.disabled = value;
    });
  updateActions();
  updateRepositoryControls();
}
function keyOf(view) {
  return `${view.workspace}:${view.asset.id}`;
}
function keyOfID(workspaceID, assetID) {
  return `${workspaceID}:${assetID}`;
}
function splitKey(key) {
  const index = key.indexOf(":");
  return { workspace: key.slice(0, index), assetID: key.slice(index + 1) };
}
function memberByID(id) {
  return view?.members.find((member) => member.id === id) || null;
}
function memberName(id) {
  const member = memberByID(id);
  const location = member?.location;
  if (!location) return member?.error ? `不可用成员 ${id.slice(0, 8)}` : id.slice(0, 8);
  return location.backend === "github"
    ? `${location.owner}/${location.name}`
    : location.path.split("/").filter(Boolean).at(-1);
}
function memberForAsset(assetView) {
  return memberByID(assetView.workspace);
}
function viewForKey(key) {
  if (!view) return null;
  const { workspace, assetID } = splitKey(key);
  return view.assets.find(
    (entry) => entry.workspace === workspace && entry.asset.id === assetID,
  ) || null;
}

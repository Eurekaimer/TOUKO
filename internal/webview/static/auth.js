function authDialogCurrent() {
  return Boolean($("repo-dialog")?.open) && $("repo-type")?.value === "github";
}
const authPlaintextWarning =
  "安全提示：GitHub CLI 无法使用系统密钥环，可能已把凭据保存为明文文件；请加固或删除该文件。";
function authSourceLabel(source) {
  return { github_token: "GITHUB_TOKEN", gh_token: "GH_TOKEN" }[source] || source || "环境变量";
}
// gh messages are English diagnostics. Translate the known terminal states and
// keep the security-relevant plaintext warning instead of showing raw output.
function loginDiagnostic(message) {
  const text = message || "";
  const parts = [];
  if (/timed out/i.test(text)) {
    parts.push("GitHub 授权等待超时，请重试。");
  } else if (/was cancelled/i.test(text)) {
    parts.push(/TOUKO stopped/i.test(text) ? "TOUKO 已停止，登录已取消。" : "登录已取消。");
  } else if (/was not found/i.test(text)) {
    parts.push("未检测到 GitHub CLI，请先安装登录组件。");
  } else if (/Could not open your browser/i.test(text)) {
    parts.push("无法自动打开浏览器，请手动访问授权地址。");
  } else if (/could not read the stored credential/i.test(text)) {
    parts.push("GitHub CLI 已完成，但 TOUKO 无法读取已保存的凭据；请检查 gh 的登录状态后重试。");
  } else {
    const exit = text.match(/exit status (\d+)/i);
    parts.push(exit ? `GitHub CLI 登录失败（退出状态 ${exit[1]}），请重试。` : "GitHub CLI 登录失败，请重试。");
  }
  if (/plain\s*text/i.test(text)) parts.push(authPlaintextWarning);
  return parts.join("");
}
async function fetchLoginStatus() {
  // A poll tick and a user-triggered re-read must share one request so a slow
  // response can never overwrite a newer state with a stale one.
  if (loginStatusRequest) return loginStatusRequest;
  loginStatusRequest = (async () => {
    const value = await apiRoot("auth/login");
    if (!value?.csrf || typeof value.status !== "string")
      throw new Error("本地服务返回的 GitHub 登录状态无效；请重启 TOUKO 后重试。");
    rootCSRF = value.csrf;
    return value;
  })().finally(() => {
    loginStatusRequest = null;
  });
  return loginStatusRequest;
}
// renderAuthLogin turns the server's login state into the one visible control
// panel. The browser never receives a token: only the one-time device code and
// the fixed GitHub verification URL are shown.
function renderAuthLogin() {
  if (!$("auth-panel")) return;
  const status = loginSession?.status || "idle";
  const blocked = loginSession?.blocked_source || "";
  const available = loginSession?.available !== false;
  const starting = status === "starting" || loginStartPending;
  const waiting = starting || status === "waiting";
  const hasCode = status === "waiting" && Boolean(loginSession?.user_code);
  const showState = !blocked && available && (waiting || status === "succeeded" || status === "failed" || status === "cancelled");

  $("auth-env-block").hidden = !blocked;
  if (blocked) {
    const source = authSourceLabel(blocked);
    $("auth-env-source").textContent = `当前使用 ${source} 环境变量凭据`;
    $("auth-env-message").textContent =
      `网页登录不会覆盖或替换 ${source}。若要改用浏览器登录，请移除该环境变量并重启 TOUKO，然后重新打开此窗口。`;
  }
  $("auth-install").hidden = Boolean(blocked) || available;
  if (!blocked && !available) {
    $("auth-install-message").textContent = authInstallNotice
      || "未检测到 GitHub CLI 登录组件。安装只需一次，之后都在浏览器里点击完成，不需要学习命令行。";
  }
  $("auth-login-state").hidden = !showState;
  $("auth-main-actions").hidden = Boolean(blocked) || !available || waiting;
  $("auth-login").disabled = loginBusy;
  $("auth-login").textContent = status === "failed" || status === "cancelled"
    ? "重试浏览器登录"
    : authConfigured
      ? "切换账号或重新授权"
      : "在浏览器登录 GitHub";
  $("auth-device-box").hidden = !hasCode;
  const codeNode = $("auth-user-code");
  const codeText = hasCode ? loginSession.user_code : "";
  if (codeNode.textContent !== codeText) codeNode.textContent = codeText;
  $("auth-url-box").hidden = !(status === "waiting" && loginSession?.verification_url);
  const urlNode = $("auth-verification-url");
  const urlText = status === "waiting" ? loginSession?.verification_url || "" : "";
  if (urlNode.textContent !== urlText) urlNode.textContent = urlText;
  $("auth-wait-actions").hidden = !waiting || Boolean(blocked);
  $("auth-reopen").disabled = loginBusy || status !== "waiting" || !loginSession?.verification_url;
  $("auth-cancel").disabled = !waiting;
  $("auth-copy-code").disabled = loginBusy || !hasCode;
  $("auth-install-button").disabled = loginBusy;
  $("auth-recheck").disabled = loginBusy;

  if (!showState) return;
  if (waiting) {
    if (starting)
      $("auth-login-message").textContent =
        "正在向 GitHub 申请一次性验证码…这可能需要一点时间，可以随时取消；整个登录最长等待约 15 分钟。";
    else if (hasCode) {
      const openFailed = !loginReopenSucceeded && /Could not open your browser/i.test(loginSession?.message || "");
      $("auth-login-message").textContent = openFailed
        ? `无法自动打开浏览器。请在系统浏览器访问 ${loginSession?.verification_url || "https://github.com/login/device"} 并输入下方一次性验证码，或点击「重新打开浏览器」。`
        : "已请求系统浏览器打开 GitHub 授权页。请核对下方一次性验证码并完成授权；若窗口没有出现，请点击「重新打开浏览器」。";
    } else
      $("auth-login-message").textContent =
        "正在向 GitHub 申请一次性验证码…";
    if (loginActionError)
      $("auth-login-message").textContent += `\n${loginActionError}`;
    return;
  }
  if (status === "succeeded") {
    const warning = /plain\s*text/i.test(loginSession?.message || "") ? `\n${authPlaintextWarning}` : "";
    $("auth-login-message").textContent = (loginSuccessRefreshed
      ? "登录成功，凭据已由后端或 gh 保存。仓库读取结果显示在上方。"
      : "登录成功，正在重新读取 GitHub 身份、仓库与分支…") + warning;
    return;
  }
  if (status === "failed") {
    $("auth-login-message").textContent = loginSession?.localError
      ? `浏览器登录未完成：${loginSession.message || "请重试。"}`
      : `浏览器登录未完成。${loginDiagnostic(loginSession?.message)}`;
    return;
  }
  $("auth-login-message").textContent =
    `${loginDiagnostic(loginSession?.message) || "登录已取消。"} 可以点击下方按钮重新开始。`;
}
function stopLoginPolling() {
  clearTimeout(loginPollTimer);
  loginPollTimer = null;
  loginPollInFlight = false;
  loginPollToken++;
}
// Polling is strictly serial: the next timeout is only armed after the current
// status request settles, and every timer is invalidated when the dialog closes
// or switches away from GitHub.
function scheduleLoginPoll(delay = 1400) {
  if (loginPollTimer !== null || loginPollInFlight) return;
  const token = loginPollToken;
  loginPollTimer = setTimeout(async () => {
    loginPollTimer = null;
    if (token !== loginPollToken) return;
    if (!authDialogCurrent()) {
      stopLoginPolling();
      void cancelAuthLogin({ silent: true });
      return;
    }
    let continuePoll = false;
    loginPollInFlight = true;
    try {
      const value = await fetchLoginStatus();
      if (token !== loginPollToken) return;
      if (!authDialogCurrent()) {
        stopLoginPolling();
        void cancelAuthLogin({ silent: true });
        return;
      }
      loginSession = value;
      loginStartPending = false;
      if (value.status === "starting" || value.status === "waiting") {
        loginSuccessHandled = false;
        loginSuccessRefreshed = false;
        continuePoll = true;
      }
      renderAuthLogin();
      if (value.status === "succeeded") {
        stopLoginPolling();
        await handleLoginSucceeded();
      }
    } catch (error) {
      if (token !== loginPollToken) return;
      stopLoginPolling();
      if (authDialogCurrent()) {
        loginSession = {
          ...(loginSession || {}),
          status: "failed",
          message: error.message,
          localError: true,
        };
        renderAuthLogin();
      }
    } finally {
      loginPollInFlight = false;
      if (continuePoll && token === loginPollToken) scheduleLoginPoll();
    }
  }, delay);
}
function startBrowserLogin() {
  if (loginBusy || !authDialogCurrent()) return Promise.resolve();
  if (loginStatusRequest)
    return loginStatusRequest.catch(() => {}).then(() => startBrowserLogin());
  if (loginCancelRequest) return loginCancelRequest.then(() => startBrowserLogin());
  if (loginStartRequest) return loginStartRequest;
  loginStartRequest = performStartBrowserLogin().finally(() => {
    loginStartRequest = null;
  });
  return loginStartRequest;
}
async function performStartBrowserLogin() {
  if (loginBusy || !authDialogCurrent()) return;
  const session = repositoryDialogSequence;
  const generation = loginGeneration;
  loginBusy = true;
  loginActionError = "";
  loginStartPending = true;
  loginSuccessHandled = false;
  loginSuccessRefreshed = false;
  loginReopenSucceeded = false;
  renderAuthLogin();
  try {
    const value = await apiRoot("auth/login", {});
    if (!value || typeof value.status !== "string")
      throw new Error("本地服务返回了无效的 GitHub 登录状态。");
    if (value?.csrf) rootCSRF = value.csrf;
    loginStartPending = false;
    loginSession = value;
    if (generation !== loginGeneration) {
      await cancelAuthLogin({ silent: true });
      return;
    }
    if (session !== repositoryDialogSequence || !authDialogCurrent()) {
      await cancelAuthLogin({ silent: true });
      return;
    }
    renderAuthLogin();
    if (value.status === "succeeded") {
      stopLoginPolling();
      await handleLoginSucceeded();
    } else if (value.status === "starting" || value.status === "waiting") {
      scheduleLoginPoll(1200);
    }
  } catch (error) {
    loginStartPending = false;
    if (generation === loginGeneration && session === repositoryDialogSequence && authDialogCurrent()) {
      loginSession = {
        ...(loginSession || {}),
        status: "failed",
        message: error.message,
        localError: true,
        available: loginSession?.available !== false,
        blocked_source: loginSession?.blocked_source || "",
      };
      loginActionError = "";
    }
  } finally {
    loginBusy = false;
    if (authDialogCurrent()) renderAuthLogin();
  }
}
function cancelAuthLogin({ silent = false } = {}) {
  stopLoginPolling();
  loginActionError = "";
  loginReopenSucceeded = false;
  const active = loginStartPending || loginSession?.status === "starting" || loginSession?.status === "waiting";
  if (!active) return Promise.resolve();
  loginGeneration++;
  if (loginCancelRequest) return loginCancelRequest;
  loginCancelRequest = (async () => {
    try {
      const value = await apiRoot("auth/login/cancel", {});
      if (value?.csrf) rootCSRF = value.csrf;
      loginStartPending = false;
      loginSession = value;
      if (!silent && (value?.status === "cancelled" || value?.status === "idle"))
        toast("已取消 GitHub 登录");
    } catch (error) {
      loginStartPending = false;
      if (!silent) loginActionError = `取消登录失败：${error.message}`;
    } finally {
      loginCancelRequest = null;
      if (authDialogCurrent()) renderAuthLogin();
    }
  })();
  return loginCancelRequest;
}
async function refreshLoginStatus() {
  if (!authDialogCurrent()) return null;
  const session = repositoryDialogSequence;
  const generation = loginGeneration;
  try {
    const value = await fetchLoginStatus();
    if (generation !== loginGeneration || session !== repositoryDialogSequence || !authDialogCurrent())
      return null;
    loginSession = value;
    if (value.available) authInstallNotice = "";
    if (value.status === "starting" || value.status === "waiting") {
      loginSuccessHandled = false;
      loginSuccessRefreshed = false;
      scheduleLoginPoll(700);
    } else if (value.status === "succeeded" && !loginSuccessHandled) {
      await handleLoginSucceeded();
    }
    renderAuthLogin();
    return value;
  } catch {
    // The dialog's own read/repository controls still report network failures;
    // login status being momentarily unavailable must not invent a login result.
    return null;
  }
}
async function maybeAutoBrowserLogin() {
  if (loginAutoAttempted) return;
  loginAutoAttempted = true;
  const value = await refreshLoginStatus();
  if (!value) return;
  if (value.status === "starting" || value.status === "waiting" || value.status === "succeeded") return;
  if (value.blocked_source || value.available === false) return;
  await startBrowserLogin();
}
// The dialog always needs both the login panel state and the repository list.
// A successful login already reloads the list, so avoid issuing the same read
// twice when the panel was the first to observe success.
async function refreshRepositoryLogin() {
  const value = await refreshLoginStatus();
  if (value?.status === "succeeded" && loginSuccessHandled) return;
  await loadGitHubRepositories();
}
async function handleLoginSucceeded() {
  if (loginSuccessHandled) return;
  loginSuccessHandled = true;
  loginSuccessRefreshed = false;
  loginAutoAttempted = true;
  loginActionError = "";
  authConfigured = true;
  if (!authDialogCurrent()) return;
  $("auth-login-message").textContent = "登录成功，正在重新读取 GitHub 身份、仓库与分支…";
  try {
    await loadGitHubRepositories();
  } catch (error) {
    if (authDialogCurrent()) showError("repo-error", error);
  }
  try {
    await refreshState();
  } catch {
    // loadGitHubRepositories has already reported any actionable failure.
  }
  loginSuccessRefreshed = true;
  authConfigured = true;
  if (authDialogCurrent()) renderAuthLogin();
}
async function installAuthComponent() {
  if (loginBusy || !authDialogCurrent()) return;
  loginBusy = true;
  renderAuthLogin();
  try {
    const value = await apiRoot("auth/install", {});
    const url = value?.url || "https://cli.github.com/";
    authInstallNotice = value?.opened
      ? `已请求系统浏览器打开 GitHub CLI 安装页（${url}）。安装只需一次；完成后回到这里点击「已安装，重新检测」。若仍未检测到，请退出并重新打开 TOUKO，让系统刷新组件路径。`
      : `无法自动打开浏览器。请手动访问 ${url} 安装 GitHub CLI，再点击「已安装，重新检测」；若仍未检测到，请退出并重新打开 TOUKO。`;
  } catch (error) {
    authInstallNotice = `无法打开安装页：${error.message}`;
  } finally {
    loginBusy = false;
    renderAuthLogin();
  }
}
async function recheckLoginComponent() {
  if (loginBusy || !authDialogCurrent()) return;
  loginBusy = true;
  renderAuthLogin();
  try {
    const value = await refreshLoginStatus();
    if (!value) authInstallNotice = "重新检测失败，请稍后重试。";
    else if (value.available === false)
      authInstallNotice = "仍未检测到 GitHub CLI。若安装已完成，请退出并重新打开 TOUKO，以刷新组件路径；Windows 安装器添加的新路径不会自动传给已经运行的应用。";
  } finally {
    loginBusy = false;
    renderAuthLogin();
  }
}
async function copyAuthCode() {
  const code = loginSession?.user_code;
  if (!code) return;
  try {
    await writeClipboard(code);
    loginActionError = "";
    renderAuthLogin();
    toast("一次性验证码已复制");
  } catch {
    // Selecting the visible code is the honest fallback: no copy is claimed.
    loginActionError = "无法自动复制验证码，已选中验证码，请手动复制。";
    renderAuthLogin();
    const node = $("auth-user-code");
    node.focus();
    const range = document.createRange();
    range.selectNodeContents(node);
    const selection = window.getSelection();
    selection.removeAllRanges();
    selection.addRange(range);
  }
}

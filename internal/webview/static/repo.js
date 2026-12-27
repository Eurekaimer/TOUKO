function updateRepoWriteWarning() {
  if (!$("repo-write-warning")) return;
  const repo = repositories.find((item) => item.full_name === $("repo-choices").value);
  $("repo-write-warning").hidden = !(repo && repo.can_push === false);
}
function invalidateGitHubRequests() {
  githubRequestSequence++;
  branchRequestSequence++;
  repositoriesLoading = false;
  branchesLoading = false;
}
function validGitHubSelection() {
  return !repositoriesLoading && !branchesLoading &&
    repositories.some((repo) => repo.full_name === $("repo-choices").value) &&
    branches.some((branch) => branch.name === $("repo-branches").value);
}
function updateRepositoryControls() {
  if (!$("repo-type")) return;
  const github = $("repo-type").value === "github";
  const mode = $("repo-mode")?.value || "single";
  const libraryMode = mode === "library" || mode === "add";
  $("repo-path").disabled = busy || github;
  $("repo-branch").disabled = busy || github;
  $("repo-choices").disabled = busy || !github || repositoriesLoading || !repositories.length;
  $("repo-branches").disabled = busy || !github || repositoriesLoading || branchesLoading || !branches.length;
  $("check-auth").disabled = busy || repositoriesLoading;
  if ($("library-fields")) $("library-fields").hidden = !libraryMode;
  if ($("single-repo-fields")) $("single-repo-fields").hidden = libraryMode;
  renderLibraryChoices();
  $("repo-connect").disabled =
    busy ||
    (github && (libraryMode
      ? ![...document.querySelectorAll("#library-repos input:checked")].length
      : !validGitHubSelection()));
  $("github-fields").setAttribute("aria-busy", String(repositoriesLoading || branchesLoading));
}
// renderLibraryChoices keeps one row per accessible repository with its own
// branch select. Rows are rebuilt only when the repository list changes, so a
// branch choice made by the user survives an unrelated re-render.
function renderLibraryChoices() {
  const host = $("library-repos");
  if (!host || !repositories.length) {
    if (host) host.replaceChildren(element("p", "field-help", repositoriesLoading ? "正在读取仓库…" : "读取仓库后可以勾选成员。"));
    return;
  }
  // Members already in this library are shown checked with their real branch, so
  // the dialog reflects the configuration instead of an empty list.
  const members = new Map();
  for (const member of view?.members || []) {
    const location = member.location;
    if (location?.backend === "github")
      members.set(`${location.owner}/${location.name}`, location.branch);
  }
  const signature = `${repositories.length}:${repositories[0]?.full_name}:${[...members].sort().join(",")}`;
  if (host.dataset.signature === signature) return;
  host.dataset.signature = signature;
  host.replaceChildren();
  repositories.forEach((repo, index) => {
    const row = element("div", "library-repo-row");
    const checkbox = element("input");
    checkbox.type = "checkbox";
    checkbox.id = `library-repo-${index}`;
    checkbox.value = repo.full_name;
    const joined = members.get(repo.full_name);
    checkbox.checked = joined !== undefined;
    const label = element("label", "", `${repo.full_name}${repo.private ? " · 私有" : ""}${repo.can_push ? "" : " · 只读"}`);
    label.setAttribute("for", checkbox.id);
    const select = element("select");
    select.dataset.repository = repo.full_name;
    select.disabled = !checkbox.checked;
    select.append(new Option("默认分支", ""));
    if (joined !== undefined) {
      select.replaceChildren(new Option(joined, joined));
      select.value = joined;
      select.dataset.loaded = "true";
    }
    // A member row states membership in words; a checked box alone is easy to
    // miss in a long repository list.
    if (joined !== undefined) row.classList.add("is-member");
    select.addEventListener("focus", () => loadLibraryBranches(repo.full_name, select));
    checkbox.addEventListener("change", () => {
      select.disabled = !checkbox.checked || !!select.dataset.loaded;
      if (checkbox.checked) void loadLibraryBranches(repo.full_name, select);
      updateRepositoryControls();
    });
    row.append(checkbox, label, select);
    host.append(row);
  });
}
async function loadLibraryBranches(repository, select) {
  if (select.dataset.loading === "true") return;
  select.dataset.loading = "true";
  try {
    const value = await apiRoot(`branches?repository=${encodeURIComponent(repository)}`);
    const repo = repositories.find((item) => item.full_name === repository);
    select.replaceChildren(
      ...value.branches.map((branch) => new Option(
        `${branch.name}${branch.name === repo?.default_branch ? " · 默认" : ""}`,
        branch.name,
      )),
    );
    select.value = repo?.default_branch && value.branches.some((branch) => branch.name === repo.default_branch)
      ? repo.default_branch
      : value.branches[0]?.name || "";
    if (!select.dataset.loaded || select.dataset.loaded === "true") {
      const previous = select.value;
      if (previous && value.branches.some((branch) => branch.name === previous)) select.value = previous;
    }
    select.dataset.loaded = "true";
    select.disabled = !select.closest(".library-repo-row").querySelector("input").checked;
  } catch (error) {
    select.replaceChildren(new Option("分支读取失败", ""));
    select.dataset.loaded = "error";
    showError("repo-error", error);
  } finally {
    select.dataset.loading = "false";
  }
}
function resetBranchChoices(message) {
  branchRequestSequence++;
  branches = [];
  branchesLoading = false;
  $("repo-branches").replaceChildren(new Option(message, ""));
  $("repo-branch-help").textContent = message;
}
async function loadRepositoryBranches(preferredBranch = "") {
  resetBranchChoices("正在读取全部分支…");
  const repository = $("repo-choices").value;
  const repo = repositories.find((item) => item.full_name === repository);
  updateRepoWriteWarning();
  if (!repo) {
    resetBranchChoices("请先选择仓库");
    updateRepositoryControls();
    return;
  }
  const request = branchRequestSequence;
  const githubRequest = githubRequestSequence;
  const current = () => request === branchRequestSequence &&
    githubRequest === githubRequestSequence && $("repo-dialog").open &&
    $("repo-type").value === "github" && $("repo-choices").value === repository;
  branchesLoading = true;
  clearError("repo-error");
  updateRepositoryControls();
  try {
    const value = await apiRoot(`branches?repository=${encodeURIComponent(repository)}`);
    if (!current()) return;
    branches = value.branches;
    if (!branches.length) {
      $("repo-branches").replaceChildren(new Option("此仓库没有可用分支", ""));
      $("repo-branch-help").textContent = "此仓库暂无分支，请先在 GitHub 添加 README 或提交。";
      return;
    }
    $("repo-branches").replaceChildren(...branches.map((branch) => new Option(
      `${branch.name}${branch.name === repo.default_branch ? " · 默认" : ""}${branch.protected ? " · 受保护" : ""}`,
      branch.name,
    )));
    $("repo-branches").value = [preferredBranch, repo.default_branch, branches[0].name]
      .find((name) => branches.some((branch) => branch.name === name));
    $("repo-branch-help").textContent = `已读取 ${branches.length} 个分支${repo.can_push ? "" : " · 当前仓库只读，不能发布"}`;
  } catch (error) {
    if (!current()) return;
    branches = [];
    $("repo-branches").replaceChildren(new Option("分支读取失败", ""));
    $("repo-branch-help").textContent = "分支读取失败，请重试。";
    showError("repo-error", error);
  } finally {
    if (current()) {
      branchesLoading = false;
      updateRepositoryControls();
    }
  }
}
async function loadGitHubRepositories() {
  if (busy || !$("repo-dialog").open || $("repo-type").value !== "github") return;
  const preferredRepository = $("repo-choices").value;
  const preferredBranch = $("repo-branches").value;
  invalidateGitHubRequests();
  const request = githubRequestSequence;
  const current = () => request === githubRequestSequence &&
    $("repo-dialog").open && $("repo-type").value === "github";
  repositories = [];
  repositoriesLoading = true;
  $("repo-choices").replaceChildren(new Option("正在读取仓库…", ""));
  $("repo-choice-help").textContent = "正在读取仓库…";
  $("auth-status").textContent = "正在读取登录状态…";
  $("library-repos").replaceChildren(element("p", "field-help", "正在读取仓库…"));
  $("library-repos").dataset.signature = "";
  resetBranchChoices("请等待仓库列表加载");
  updateRepoWriteWarning();
  clearError("repo-error");
  updateRepositoryControls();
  try {
    const auth = await apiRoot("auth");
    if (!current()) return;
    authConfigured = Boolean(auth.configured);
    $("auth-status").textContent = auth.configured
      ? `已登录：${auth.login}`
      : "未登录 GitHub";
    if (!auth.configured) {
      $("repo-choices").replaceChildren(new Option("请先登录 GitHub", ""));
      $("repo-choice-help").textContent = "请先登录 GitHub，授权完成后会自动读取仓库。";
      resetBranchChoices("请先登录");
      void maybeAutoBrowserLogin();
      return;
    }
    $("auth-status").textContent += " · 正在读取仓库…";
    const value = await apiRoot("repos");
    if (!current()) return;
    repositories = value.repositories;
    $("auth-status").textContent = `已登录：${auth.login}`;
    $("repo-choices").replaceChildren(
      new Option(repositories.length ? `请选择仓库（共 ${repositories.length} 个）` : "没有可访问仓库", ""),
      ...repositories.map((repo) => new Option(
        `${repo.full_name} · ${repo.private ? "私有" : "公开"} · ${repo.can_push ? "可写" : "只读"}`,
        repo.full_name,
      )),
    );
    $("repo-choice-help").textContent = repositories.length
      ? `已读取 ${repositories.length} 个仓库。只读仓库可浏览，不能发布。`
      : "当前账号没有可访问仓库，请检查 GitHub 权限后重新检测。";
    $("library-repos").dataset.signature = "";
    updateRepositoryControls();
    const location = firstUsableMember()?.location;
    const connectedRepository = location?.backend === "github" ? `${location.owner}/${location.name}` : "";
    const selectedRepository = [preferredRepository, connectedRepository]
      .find((name) => repositories.some((repo) => repo.full_name === name));
    if (selectedRepository) {
      $("repo-choices").value = selectedRepository;
      repositoriesLoading = false;
      updateRepoWriteWarning();
      void loadRepositoryBranches(selectedRepository === preferredRepository ? preferredBranch : "");
    } else {
      resetBranchChoices(repositories.length ? "请先选择仓库" : "没有可用仓库，无法读取分支");
      updateRepoWriteWarning();
    }
  } catch (error) {
    if (!current()) return;
    repositories = [];
    $("repo-choices").replaceChildren(new Option("GitHub 仓库读取失败", ""));
    if (error.status === 401 || error.code === "unauthorized") {
      $("repo-choice-help").textContent = "登录已失效，请重新登录 GitHub。";
      $("auth-status").textContent = "登录已失效";
      void maybeAutoBrowserLogin();
    } else if (error.code === "forbidden") {
      $("repo-choice-help").textContent = "当前账号无权读取仓库，请切换账号或联系管理员。";
      $("auth-status").textContent = "访问受限";
    } else {
      $("repo-choice-help").textContent = "仓库读取失败，请检查网络或权限后重试。";
      $("auth-status").textContent = "读取失败";
    }
    resetBranchChoices("请先重新读取仓库");
    updateRepoWriteWarning();
    showError("repo-error", error);
  } finally {
    if (current()) {
      repositoriesLoading = false;
      updateRepositoryControls();
    }
  }
}
async function openRepository() {
  if (busy || $("repo-dialog").open) return;
  // A cancellation or start request from the previous dialog must join before
  // a new login can start; otherwise the old request could terminate the new
  // browser session.
  if (loginStartRequest) await loginStartRequest;
  if (loginCancelRequest) await loginCancelRequest;
  if (loginStatusRequest) {
    try {
      await loginStatusRequest;
    } catch {
      // A stale read from the closed dialog is discarded by its poll token.
    }
  }
  if (busy || $("repo-dialog").open) return;
  const session = ++repositoryDialogSequence;
  invalidateGitHubRequests();
  stopLoginPolling();
  loginSession = null;
  loginAutoAttempted = false;
  loginSuccessHandled = false;
  loginSuccessRefreshed = false;
  loginStartPending = false;
  loginReopenSucceeded = false;
  loginActionError = "";
  authInstallNotice = "";
  repositories = [];
  $("repo-choices").replaceChildren(new Option("尚未读取仓库", ""));
  $("library-repos").replaceChildren(element("p", "field-help", "读取仓库后可以勾选成员。"));
  $("library-repos").dataset.signature = "";
  resetBranchChoices("请先选择仓库");
  if ($("repo-mode")) $("repo-mode").value = view?.kind === "library" ? "add" : "single";
  if ($("repo-advanced")) $("repo-advanced").open = $("repo-mode")?.value !== "single";
  const location = firstUsableMember()?.location;
  if (location) {
    $("repo-type").value = location.backend === "github" ? "github" : "local-use";
    if (location.backend !== "github") {
      $("repo-path").value = location.path || "";
      $("repo-branch").value = location.branch;
    }
  }
  updateRepositoryFields();
  clearError("repo-error");
  $("repo-progress").hidden = true;
  closeNavigation();
  showDialog("repo-dialog");
  if ($("repo-type").value === "github") {
    void refreshRepositoryLogin();
  }
  $("workspace-links").replaceChildren(element("p", "field-help", "正在读取已连接工作区…"));
  $("repo-workspace").hidden = true;
  try {
    const value = await apiRoot("workspaces");
    if (session !== repositoryDialogSequence || !$("repo-dialog").open) return;
    $("repo-workspace").hidden = !value.workspaces.length;
    $("workspace-links").replaceChildren();
    $("library-nav").replaceChildren();
    for (const item of value.workspaces) {
      const location = item.location;
      const name = location
        ? location.backend === "github"
          ? `${location.owner}/${location.name}`
          : location.path
        : "默认连接入口";
      const link = element("a", "workspace-link", `${name}${location?.branch ? ` · ${location.branch}` : ""}`);
      link.href = item.url;
      link.addEventListener("click", (event) => {
        if (busy) event.preventDefault();
      });
      if (item.id === value.current) {
        link.setAttribute("aria-current", "page");
        link.append(element("span", "muted", "当前工作区"));
      }
      $("workspace-links").append(link);
    }
    if (!value.workspaces.length)
      $("workspace-links").append(element("p", "field-help", "还没有已连接的工作区。"));
  } catch (error) {
    if (session !== repositoryDialogSequence || !$("repo-dialog").open) return;
    $("repo-workspace").hidden = false;
    $("repo-workspace").open = true;
    $("workspace-links").replaceChildren(element("p", "field-help", `工作区列表读取失败：${error.message}`));
  }
  try {
    const value = await apiRoot("libraries");
    if (session !== repositoryDialogSequence || !$("repo-dialog").open) return;
    $("library-nav").replaceChildren();
    for (const library of value.libraries) {
      const row = element("div", "library-entry");
      const current = view?.kind === "library" && view.library?.id === library.id;
      const link = element("a", "workspace-link", library.name);
      link.href = `/l/${library.id}/`;
      link.append(element("span", "muted", `${library.member_count} 个仓库`));
      if (current) {
        link.setAttribute("aria-current", "page");
        link.append(element("span", "muted", "当前图库"));
      }
      link.addEventListener("click", (event) => {
        if (busy) event.preventDefault();
      });
      row.append(link);
      // The per-member list is what makes a library manageable: each repository
      // can be opened on its own, with its own staging and publication.
      const detail = element("div", "library-members");
      detail.append(element("small", "muted", "正在读取成员…"));
      row.append(detail);
      $("library-nav").append(row);
      void loadLibraryMembers(library.id, detail, session);
    }
  } catch (error) {
    if (session !== repositoryDialogSequence || !$("repo-dialog").open) return;
    $("library-nav").replaceChildren(element("p", "sidebar-hint", `图库列表读取失败：${error.message}`));
  }
}
// loadLibraryMembers fills one library's member list. It is read-only: opening a
// member only navigates, so a mis-click cannot change a repository's state.
async function loadLibraryMembers(id, host, session) {
  try {
    const detail = await api("detail", undefined, `/l/${id}`);
    if (session !== repositoryDialogSequence || !$("repo-dialog").open) return;
    host.replaceChildren();
    for (const member of detail.members || []) {
      const location = member.location;
      const name = location
        ? location.backend === "github"
          ? `${location.owner}/${location.name} · ${location.branch}`
          : `${location.path} · ${location.branch}`
        : "未连接";
      const item = element("a", "workspace-link member", name);
      item.href = member.url;
      if (member.error) item.append(element("span", "muted", member.error));
      host.append(item);
    }
    if (!(detail.members || []).length)
      host.append(element("small", "muted", "这个图库还没有成员。"));
  } catch (error) {
    if (session !== repositoryDialogSequence) return;
    host.replaceChildren(element("small", "muted", `成员读取失败：${error.message}`));
  }
}
function updateRepositoryFields() {
  const type = $("repo-type").value;
  const github = type === "github";
  const mode = $("repo-mode")?.value || "single";
  const libraryMode = github && (mode === "library" || mode === "add");
  $("local-fields").hidden = github;
  $("github-fields").hidden = !github;
  if ($("repo-auth")) $("repo-auth").hidden = !github;
  $("library-fields").hidden = !libraryMode;
  $("single-repo-fields").hidden = libraryMode;
  if ($("repo-advanced") && mode !== "single") $("repo-advanced").open = true;
  $("repo-path").required = !github;
  $("repo-choices").required = github && !libraryMode;
  $("repo-branches").required = github && !libraryMode;
  $("library-name").required = github && mode === "library";
  if (mode === "add" && view?.kind === "library")
    $("library-name").value = view.library?.name || "";
  $("local-path-help").textContent =
    type === "local-create"
      ? "目录不存在或为空即可创建。"
      : "填写已有仓库的绝对路径。";
  updateRepositoryControls();
}
function librarySelection() {
  return [...document.querySelectorAll("#library-repos input:checked")].map((checkbox) => {
    const select = checkbox.closest(".library-repo-row").querySelector("select");
    return { repository: checkbox.value, branch: select.value };
  });
}
function result(title, fields, explanation) {
  $("result-heading").textContent = title;
  const body = $("result-body");
  body.replaceChildren();
  if (explanation) body.append(element("p", "", explanation));
  const values = element("dl");
  for (const [key, value] of fields)
    values.append(element("dt", "", key), element("dd", "", value));
  body.append(values);
  showDialog("result-dialog");
}
function openImport() {
  if (busy || !view) return;
  if (!firstUsableMember()) {
    void openRepository();
    return;
  }
  const initialized = view.members.filter((member) => member.location && member.initialized);
  $("import-initialization").hidden = initialized.length > 0;
  $("import-result").hidden = true;
  clearError("import-error");
  // Repository-level import always names its member: scanning never spreads one
  // repository's files across the library automatically.
  $("import-member-field").hidden = initialized.length < 2;
  $("import-member").replaceChildren(
    ...initialized.map((member) => new Option(memberName(member.id), member.id)),
  );
  closeNavigation();
  showDialog("import-dialog", "import-directory");
}
function selectedImportMember() {
  const id = $("import-member").value;
  return memberByID(id) || view.members.find((member) => member.initialized) || null;
}
// --- Optional Cloudflare mirror -------------------------------------------
// The server owns every eligibility decision (committed asset, matching
// receipt, live HEAD). The page only mirrors those states so a pending or
// failed mirror disables Cloudflare copying instead of silently falling back
// to another provider.

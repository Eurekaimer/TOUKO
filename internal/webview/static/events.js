function bindEvents() {
  bindSettingsSections();
  $("archive-status").addEventListener("toggle", renderArchivePanel);
  document
    .querySelectorAll("[data-close]")
    .forEach((node) =>
      node.addEventListener("click", () => hideDialog(node.closest("dialog"))),
    );
  document.querySelectorAll("dialog").forEach((dialog) => {
    dialog.addEventListener("cancel", (event) => {
      if (busy || (dialog.id === "settings-dialog" && settings.saving))
        event.preventDefault();
    });
    dialog.addEventListener("close", () => {
      if (dialog.id === "preview-dialog") {
        // Closing the detail view must not keep the full-resolution original
        // decoded in the WebView while the user returns to the gallery.
        $("preview-image").src = CARD_IMAGE_BLANK;
      }
      if (dialog.id === "upload-dialog") {
        uploadSequence++;
        releaseUploadFiles();
      }
      if (dialog.id === "repo-dialog" && !dialog.open) {
        repositoryDialogSequence++;
        invalidateGitHubRequests();
        stopLoginPolling();
        void cancelAuthLogin({ silent: true });
      }
      if (dialog.id === "settings-dialog") {
        settings.loadToken++;
        settings.loading = false;
        settings.formMemberID = "";
        settings.ready = false;
        localCopy.token++;
        localCopy.custom = false;
        clearCloudflareSecrets();
        clearError("settings-error");
        clearError("local-copy-error");
      }
      const origin = focusOrigins.get(dialog);
      if (origin?.isConnected) origin.focus();
    });
  });
  syncNavigation();
  new ResizeObserver(syncNavigation).observe(document.documentElement);
  $("toggle-nav").addEventListener("click", toggleNavigation);
  document.addEventListener("pointerdown", (event) => {
    if (drawerOpen && !event.target.closest("#toggle-nav, #sidebar")) closeNavigation();
  });
  $("all-assets").addEventListener("click", () => {
    resetFilters();
    closeNavigation();
  });
  $("clear-filters").addEventListener("click", resetFilters);
  $("open-pending").addEventListener("click", openPending);
  $("open-publish").addEventListener("click", openPending);
  $("open-repo").addEventListener("click", openRepository);
  $("open-upload").addEventListener("click", () => openUpload());
  $("open-import").addEventListener("click", openImport);
  $("open-settings").addEventListener("click", openSettings);
  $("reset-display").addEventListener("click", resetAppearance);
  for (const kind of ["collection", "tag"]) {
    $(`${kind}-toggle`).addEventListener("click", () => {
      const toggle = $(`${kind}-toggle`);
      const panel = $(`${kind}-panel`);
      const expanded = toggle.getAttribute("aria-expanded") === "true";
      toggle.setAttribute("aria-expanded", String(!expanded));
      panel.hidden = expanded;
    });
    $(`${kind}-prev`).addEventListener("click", () => {
      filterPages[kind]--;
      renderFilterPage(kind);
    });
    $(`${kind}-next`).addEventListener("click", () => {
      filterPages[kind]++;
      renderFilterPage(kind);
    });
  }
  for (const field of cloudflareSecretFields) {
    $(field.toggle).addEventListener("click", () => {
      const input = $(field.input);
      setSecretVisibility(field, input.type === "password");
    });
  }
  $("settings-member").addEventListener("change", () => {
    settings.memberID = $("settings-member").value;
    clearCloudflareSecrets();
    clearError("settings-error");
    clearError("local-copy-error");
    renderLocalPaths();
    void loadCloudflareSettings();
    void loadLocalCopy();
  });
  $("local-copy-destination").addEventListener("input", syncLocalCopyControls);
  $("local-copy-move-button").addEventListener("click", () => void moveLocalCopy(false));
  $("local-copy-reset").addEventListener("click", () => void moveLocalCopy(true));
  $("hash-cache-enabled").addEventListener("change", (event) =>
    void loadHashSettings({ enabled: event.target.checked }),
  );
  $("hash-cache-check").addEventListener("click", () => void loadHashSettings({ duplicates: true }));
  $("upload-timestamp").addEventListener("change", (event) => {
    $("upload-filename").disabled = event.target.checked;
  });
  $("settings-form").addEventListener("submit", saveCloudflareSettings);
  for (const [field, id] of [["ui_scale", "ui-scale"], ["font_scale", "font-scale"]]) {
    $(id).addEventListener("input", () => changeAppearance(field, Number($(id).value)));
  }
  document.addEventListener("wheel", zoomFontWheel, { passive: false });
  $("upload-paste").addEventListener("click", () => void readUploadFiles());
  if (desktop?.dialog) {
    $("upload-files").addEventListener("click", (event) => {
      event.preventDefault();
      void readUploadFiles(desktop.dialog);
    });
  }
  const lightbox = $("upload-lightbox");
  $("lightbox-prev").addEventListener("click", () => showUploadImage(lightboxIndex - 1));
  $("lightbox-next").addEventListener("click", () => showUploadImage(lightboxIndex + 1));
  lightbox.addEventListener("keydown", (event) => {
    if (event.key === "ArrowLeft") showUploadImage(lightboxIndex - 1);
    if (event.key === "ArrowRight") showUploadImage(lightboxIndex + 1);
  });
  lightbox.addEventListener("click", (event) => {
    if (event.target === lightbox || event.target === $("lightbox-image")) lightbox.close();
  });
  lightbox.addEventListener("close", () => $("lightbox-image").removeAttribute("src"));
  $("search").addEventListener("input", () => {
    filters.query = $("search").value;
    clearTimeout(searchTimer);
    searchTimer = setTimeout(renderGallery, 120);
  });
  $("namespace-filter").addEventListener("change", () => {
    filters.namespace = $("namespace-filter").value;
    renderGallery();
  });
  $("directory-filter").addEventListener("change", () => {
    filters.directory = $("directory-filter").value;
    renderGallery();
  });
  $("source-filter")?.addEventListener("change", () => {
    filters.source = $("source-filter").value;
    renderGallery();
  });
  $("sort").addEventListener("change", () => {
    filters.sort = $("sort").value;
    renderGallery();
  });
  $("clear-selection").addEventListener("click", () => {
    selected.clear();
    updateSelectionUI();
  });
  $("select-visible").addEventListener("change", () => {
    for (const entry of visibleAssets()) {
      const key = keyOf(entry);
      if ($("select-visible").checked) selected.add(key);
      else selected.delete(key);
    }
    updateSelectionUI();
  });
  $("gallery-more").addEventListener("click", loadMoreGallery);
  if ("IntersectionObserver" in window) {
    cardImageObserver = new IntersectionObserver(
      (entries) => {
        for (const entry of entries) syncCardImage(entry.target, entry.isIntersecting);
      },
      { rootMargin: CARD_IMAGE_MARGIN },
    );
    galleryMoreObserver = new IntersectionObserver(
      (entries) => {
        if (entries.some((entry) => entry.isIntersecting)) loadMoreGallery();
      },
      { rootMargin: "800px 0px" },
    );
    galleryMoreObserver.observe($("gallery-more-wrap"));
  }
  $("remove-selected").addEventListener("click", () =>
    removeAssets([...selected]),
  );
  $("remove-current").addEventListener("click", () =>
    removeAssets([currentKey]),
  );
  $("refresh-state").addEventListener("click", async () => {
    if (busy) return;
    try {
      await refreshState();
      toast("图库已刷新");
    } catch (error) {
      showError("page-error", error);
    }
  });
  $("sync").addEventListener("click", () =>
    runMemberOperation("sync", {
      run: (member, onProgress) => apiMember(member, "sync", {}, onProgress),
      success: "已同步全部成员",
      describe: (value) => `HEAD ${String(value.head || "").slice(0, 8) || "已更新"}`,
    }),
  );
  $("reindex").addEventListener("click", () =>
    runMemberOperation("reindex", {
      run: (member) => apiMember(member, "reindex", {}),
      success: "已从各仓库固定快照重建索引，未发布修改保留",
      skipUninitialized: true,
    }),
  );
  $("import-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const member = selectedImportMember();
    if (!member) return;
    $("import-result").hidden = true;
    clearError("import-error");
    setBusy(true);
    try {
      const value = await apiMember(member, "import", {
        directory: $("import-directory").value.trim(),
        namespace: $("import-namespace").value.trim(),
        tags: list($("import-tags").value),
        collections: list($("import-collections").value),
      });
      $("import-result").textContent = `${memberName(member.id)}：${value.imported} 张已暂存，${value.skipped} 张已跳过。图片保留原仓库路径；尚未发布，必须在「待发布」中提交才会写入管理元数据。`;
      $("import-result").hidden = false;
      await refreshState();
    } catch (error) {
      showError("import-error", error);
    } finally {
      setBusy(false);
    }
  });
  $("setup-action").addEventListener("click", async () => {
    if (!view?.members.some((member) => member.location)) {
      openRepository();
      return;
    }
    await runMemberOperation("init", {
      members: view.members.filter((member) => member.location && !member.initialized),
      run: (member) => apiMember(member, "init", {}),
      success: "TOUKO 仓库已就绪",
    });
  });
  $("verify").addEventListener("click", async () => {
    const value = await runMemberOperation("verify", {
      run: (member) => apiMember(member, "verify", {}),
      skipUninitialized: true,
    });
    if (!value) return;
    const rows = value.results.map((row) => [
      memberName(row.workspace),
      row.ok ? `${row.value.assets} 张图 · ${row.value.objects} 个对象 · HEAD ${String(row.value.head || "").slice(0, 8)}` : row.error,
    ]);
    result(
      value.failed.length ? "部分成员校验失败" : "全部成员校验通过",
      rows.length ? rows : [["结果", "没有可校验的成员"]],
      "校验的是每个仓库后端固定 HEAD 上的完整元数据与图片文件，不包含还没发布的修改；不会自动获取远端更新，请先按需同步。",
    );
  });
  if (desktop?.externalOpen) $("preview-open-external").textContent = "用默认程序打开";
  $("preview-open-external").addEventListener("click", openOriginal);
  $("preview-image").addEventListener("dblclick", openOriginal);
  $("preview-image").addEventListener("error", () => {
    $("preview-image").hidden = true;
    $("preview-image-error").hidden = false;
  });
  $("add-tag").addEventListener("click", () => addPreviewValues("tags", "new-tag"));
  $("add-collection").addEventListener("click", () => addPreviewValues("collections", "new-collection"));
  $("edit-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const entry = viewForKey(currentKey);
    const member = entry ? memberForAsset(entry) : null;
    if (!member) return;
    const key = currentKey;
    const value = await mutate(
      () =>
        apiMember(member, `assets/${entry.asset.id}/edit`, {
          title: $("edit-title").value,
          tags: selectedPreviewValues("tags"),
          collections: selectedPreviewValues("collections"),
        }),
      "edit-error",
      "修改已保存到待发布区",
    );
    if (value) openPreview(key);
  });
  $("copy-url").addEventListener("click", () => copyDelivery(false));
  $("copy-markdown").addEventListener("click", () => copyDelivery(true));
  $("url-provider").addEventListener("change", () => {
    clearError("edit-error");
    updateDeliveryControls();
    void loadDeliveryURL();
  });
  $("cloudflare-sync").addEventListener("click", async () => {
    const entry = currentKey ? viewForKey(currentKey) : null;
    const member = entry ? memberForAsset(entry) : null;
    if (!member || busy) return;
    const value = await syncCloudflareMembers([member], {
      success: "Cloudflare 同步完成",
    });
    if (value?.failed.length) {
      const details = value.results
        .filter((row) => !row.ok)
        .map((row) => `${memberName(row.workspace)}：${row.error}`)
        .join("\n");
      showError("edit-error", new Error(details || "Cloudflare 同步未完成，请重试。"));
    }
  });
  $("cloudflare-sync-all").addEventListener("click", async () => {
    if (busy) return;
    await syncCloudflareMembers(cloudflareEnabledMembers(), {
      success: "Cloudflare 同步完成",
    });
  });
  $("upload-webp").addEventListener("change", () => {
    $("upload-webp-quality").disabled = !$("upload-webp").checked;
    clearUploadEstimates();
    void estimateUploads();
  });
  let qualityTimer;
  $("upload-webp-quality").addEventListener("input", () => {
    $("upload-webp-quality").disabled = !$("upload-webp").checked;
    clearTimeout(qualityTimer);
    qualityTimer = setTimeout(() => {
      clearUploadEstimates();
      void estimateUploads();
    }, 400);
  });
  $("upload-files").addEventListener("change", () => {
    // Appending keeps files pasted earlier; clearing value allows picking the
    // same file again after it has been removed.
    setUploadFiles([...$("upload-files").files]);
    $("upload-files").value = "";
  });
  $("upload-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    if (readingFiles || !uploadFiles.length) return;
    const value = await mutate(upload, "upload-error");
    if (value) {
      if (value.failed?.length) {
        toast(`${value.results?.length || 0} 张已暂存，${value.failed.length} 张失败并保留在队列中`);
      } else {
        $("upload-dialog").close();
        const count = value.results?.length ?? value.assets?.length ?? 0;
        toast(`${count} 张图片已加入待发布区，尚未提交`);
      }
    }
  });
  document.addEventListener("dragover", (event) => {
    if ([...event.dataTransfer.types].includes("Files")) {
      event.preventDefault();
      $("drop-zone").classList.add("drag-over");
    }
  });
  document.addEventListener("dragleave", (event) => {
    if (!event.relatedTarget) $("drop-zone").classList.remove("drag-over");
  });
  document.addEventListener("drop", (event) => {
    if (![...event.dataTransfer.types].includes("Files")) return;
    event.preventDefault();
    $("drop-zone").classList.remove("drag-over");
    const dialog = document.querySelector("dialog[open]");
    if (lightbox.open || (dialog && dialog.id !== "upload-dialog")) {
      toast("请先关闭当前对话框，再拖入图片。");
      return;
    }
    openUpload([...event.dataTransfer.files]);
  });
  document.addEventListener("paste", (event) => {
    if (lightbox.open || readingFiles) return;
    const files = [...(event.clipboardData?.files || [])];
    const fromItems = [...(event.clipboardData?.items || [])]
      .filter((item) => item.kind === "file")
      .map((item) => item.getAsFile())
      .filter(Boolean);
    const candidates = files.length ? files : fromItems;
    if (!candidates.length) {
      // A URI-only clipboard has no file bytes; never request an arbitrary path.
      if ($("upload-dialog").open && event.clipboardData?.getData("text/uri-list"))
        showError(
          "upload-error",
          "剪贴板里只有本地文件路径，浏览器无法读取。请使用「选择文件」或拖放，或改用桌面版粘贴。",
        );
      return;
    }
    const images = candidates.filter((file) => supportedClipboardType(file.type));
    if (!images.length) return;
    event.preventDefault();
    if ($("upload-dialog").open) setUploadFiles(images);
    else openUpload(images);
  });
  document.addEventListener("keydown", (event) => {
    if (zoomKey(event)) return;
    if ((event.ctrlKey || event.metaKey) && !event.altKey && !event.shiftKey &&
        event.key.toLowerCase() === "b" && !document.querySelector("dialog[open]") &&
        !event.target.closest("input, textarea, select, [contenteditable]")) {
      event.preventDefault();
      if (!event.repeat) toggleNavigation();
      return;
    }
    const pasteRequest =
      (event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "v";
    if (pasteRequest && desktop?.clipboard && $("upload-dialog").open && !lightbox.open && !busy && !readingFiles) {
      const active = document.activeElement;
      const typing =
        ["INPUT", "TEXTAREA", "SELECT"].includes(active?.tagName) ||
        active?.isContentEditable;
      if (!typing) {
        event.preventDefault();
        void readUploadFiles();
        return;
      }
    }
    if (
      event.key === "/" &&
      !document.querySelector("dialog[open]") &&
      !["INPUT", "TEXTAREA", "SELECT"].includes(document.activeElement.tagName)
    ) {
      event.preventDefault();
      $("search").focus();
    }
    if (event.key === "Escape" && !document.querySelector("dialog[open]"))
      closeNavigation();
  });
  $("commit-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const message = $("commit-message").value.trim();
    if (!message) return;
    const pending = view.members.filter((member) =>
      !archiveJobs.has(member.id) &&
      (view.changes.some((entry) => entry.workspace === member.id) || member.publication),
    );
    if (!pending.length) {
      showError("pending-error", "请等待后台归档完成；归档失败时可在主界面重试。");
      return;
    }
    await publishMembers(pending, message);
  });
  $("retry-pending").addEventListener("click", () => $("retry-operation").click());
  $("retry-operation").addEventListener("click", async () => {
    if (!operationRetry || busy) return;
    const action = operationRetry.action;
    if (action === "remove") {
      const groups = operationRetry.selection;
      const failed = operationRetry.failed;
      const value = await runMemberOperation("remove", {
        members: failed.map(memberByID).filter(Boolean),
        run: async (member) => apiMember(member, "remove", { selectors: groups.get(member.id) }),
      });
      if (value && !value.failed.length) operationRetry = null;
      renderOperationResults();
      return;
    }
    const members = operationRetry.failed.map(memberByID).filter(Boolean);
    if (action === "commit") return publishMembers(members, $("commit-message").value.trim());
    const value = await runMemberOperation(action, {
      members,
      run: (member, onProgress) =>
        action === "cloudflare/sync"
          ? apiMember(member, "cloudflare/sync", { dry_run: false })
          : action === "sync"
            ? apiMember(member, action, {}, onProgress)
            : apiMember(member, action, {}),
    });
    if (value && !value.failed.length) operationRetry = null;
    renderOperationResults();
  });
  $("dismiss-operation")?.addEventListener("click", () => {
    operationRetry = null;
    renderOperationResults();
  });
  $("reset-staged").addEventListener("click", () =>
    confirm(
      "丢弃全部未发布修改？",
      `待发布区里的新增、编辑和移除都会从 ${view.members.length} 个成员中丢弃，而且不能撤销。仓库里已经发布过的历史不会改变。\n如果有还没确认的发布，服务会先核实远端结果。`,
      async () => {
        const value = await runMemberOperation("reset", {
          run: (member) => apiMember(member, "reset", { confirm: true }),
          success: "待发布修改已清空",
        });
        if (value && !value.failed.length) {
          $("confirm-dialog").close();
          $("pending-dialog").close();
          // Reset already succeeded; the optional mirror may still have
          // pending deletes or failed objects and needs its own sync.
          if (cloudflareNeedsRepair())
            toast("待发布修改已清空；Cloudflare 镜像仍需同步，请用「同步 Cloudflare」。");
        }
      },
    ),
  );
  $("confirm-action").addEventListener("click", () => {
    if (!busy && confirmOperation) void confirmOperation();
  });
  $("repo-type").addEventListener("change", () => {
    invalidateGitHubRequests();
    updateRepositoryFields();
    clearError("repo-error");
    if ($("repo-type").value === "github") {
      void refreshRepositoryLogin();
    } else {
      stopLoginPolling();
      void cancelAuthLogin({ silent: true });
    }
  });
  $("repo-mode").addEventListener("change", () => {
    clearError("repo-error");
    updateRepositoryFields();
  });
  $("repo-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const type = $("repo-type").value;
    const mode = $("repo-mode")?.value || "single";
    if (busy) return;
    if (type === "github" && (mode === "library" || mode === "add")) {
      const repositoriesChosen = librarySelection();
      if (!repositoriesChosen.length) {
        showError("repo-error", new Error("请至少勾选一个仓库成员。"));
        return;
      }
      if (repositoriesChosen.some((choice) => !choice.branch)) {
        showError("repo-error", new Error("请为每个勾选的仓库选择分支。"));
        return;
      }
      const name = $("library-name").value.trim();
      if (mode === "library" && !name) {
        showError("repo-error", new Error("请填写图库名称。"));
        return;
      }
      clearError("repo-error");
      setBusy(true);
      const finishProgress = beginRepositoryProgress();
      let saved = false;
      try {
        const value =
          mode === "library"
            ? await apiRoot("libraries", { name, repositories: repositoriesChosen })
            : await api("members", { repositories: repositoriesChosen }, `/l/${view.library?.id}`);
        saved = true;
        if (mode === "library") {
          window.location.assign(value.url);
          return;
        }
        finishProgress(true);
        await refreshState();
        $("repo-dialog").close();
        toast(`已连接 ${value.added?.length || 0} 个新成员`);
        setBusy(false);
      } catch (error) {
        finishProgress(saved);
        showError("repo-error", saved
          ? new Error(`连接已保存，但无法打开或刷新；请刷新确认状态后继续。\n${error.message}`)
          : error);
        setBusy(false);
      }
      return;
    }
    if (type === "github" && !validGitHubSelection()) return;
    const input =
      type === "github"
        ? {
            backend: "github",
            repository: $("repo-choices").value,
            branch: $("repo-branches").value,
          }
        : {
            backend: "localgit",
            path: $("repo-path").value.trim(),
            branch: $("repo-branch").value.trim() || "main",
            create: type === "local-create",
          };
    clearError("repo-error");
    setBusy(true);
    const finishProgress = beginRepositoryProgress();
    let saved = false;
    try {
      const value = await apiRoot("repo", input);
      saved = true;
      window.location.assign(value.url);
    } catch (error) {
      finishProgress(saved);
      showError("repo-error", saved
        ? new Error(`连接已保存，但无法打开或刷新；请刷新确认状态后继续。\n${error.message}`)
        : error);
      setBusy(false);
    }
  });
  $("check-auth").addEventListener("click", () => {
    if (busy) return;
    $("repo-type").value = "github";
    updateRepositoryFields();
    void refreshRepositoryLogin();
  });
  $("auth-login").addEventListener("click", () => {
    void startBrowserLogin();
  });
  $("auth-cancel").addEventListener("click", () => {
    void cancelAuthLogin();
  });
  $("auth-reopen").addEventListener("click", async () => {
    if (loginBusy || loginSession?.status !== "waiting") return;
    loginBusy = true;
    loginActionError = "";
    renderAuthLogin();
    try {
      const value = await apiRoot("auth/login/open", {});
      if (value?.csrf) rootCSRF = value.csrf;
      if (value && typeof value.status === "string") loginSession = value;
      if (value?.status === "waiting" && /Could not open your browser/i.test(value.message || "")) {
        // The waiting panel reads this message and shows the fixed URL itself.
        loginReopenSucceeded = false;
        loginActionError = "";
      } else if (value?.status === "waiting") {
        loginReopenSucceeded = true;
        loginSession = { ...value, message: "" };
        toast("已重新请求打开 GitHub 授权页");
      } else if (value?.message) {
        loginActionError = value.message;
      }
      if (value?.status === "succeeded" && !loginSuccessHandled) await handleLoginSucceeded();
    } catch (error) {
      loginActionError = `无法重新打开浏览器：${error.message}`;
    } finally {
      loginBusy = false;
      renderAuthLogin();
    }
  });
  $("auth-copy-code").addEventListener("click", () => {
    void copyAuthCode();
  });
  $("auth-install-button").addEventListener("click", () => {
    void installAuthComponent();
  });
  $("auth-recheck").addEventListener("click", () => {
    void recheckLoginComponent();
  });
  $("repo-choices").addEventListener("change", () => {
    updateRepoWriteWarning();
    if (!busy) void loadRepositoryBranches();
  });
  $("repo-branches").addEventListener("change", updateRepositoryControls);
}


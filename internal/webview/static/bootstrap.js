(async () => {
  try {
    await loadAppearance();
  } catch (error) {
    showError("display-error", error);
    $("display-save-status").textContent = "未能读取本机显示设置";
    toast("未能读取显示设置；暂用 100%，详情见「设置」。");
  }
  desktop = await desktopBridge().catch(() => null);
  bindEvents();
  document.querySelector(".brand").href = `${viewPrefix}/`;
  try {
    await refreshState();
    void pollArchive();
  } catch (error) {
    showError("page-error", error);
    $("gallery").replaceChildren(
      element("div", "empty-state", "图库未能读取。请按上方提示处理后点击刷新。"),
    );
    $("gallery").setAttribute("aria-busy", "false");
  }
})();

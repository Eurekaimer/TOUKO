// Module tabs for the settings dialog. Keep this file small and dependency-free.
let activeSection = "appearance";

function settingsTabs() {
  return [...document.querySelectorAll("[data-settings-tab]")];
}

function panelFor(tab) {
  return document.getElementById(tab.getAttribute("aria-controls"));
}

function activateTab(tab, focus = false) {
  const tabs = settingsTabs();
  for (const candidate of tabs) {
    const selected = candidate === tab;
    candidate.setAttribute("aria-selected", String(selected));
    candidate.tabIndex = selected ? 0 : -1;
    const panel = panelFor(candidate);
    if (panel) panel.hidden = !selected;
  }
  activeSection = tab.dataset.settingsTab || "appearance";
  if (focus) tab.focus();
}

function keyTarget(event, tabs, index) {
  if (event.key === "ArrowRight") return tabs[(index + 1) % tabs.length];
  if (event.key === "ArrowLeft") return tabs[(index - 1 + tabs.length) % tabs.length];
  if (event.key === "Home") return tabs[0];
  if (event.key === "End") return tabs[tabs.length - 1];
  return null;
}

function bindTab(tab, index, tabs) {
  tab.addEventListener("click", () => activateTab(tab));
  tab.addEventListener("keydown", (event) => {
    const target = keyTarget(event, tabs, index);
    if (!target) return;
    event.preventDefault();
    activateTab(target, true);
  });
}

function selectSettingsSection(name) {
  const tab = settingsTabs().find((item) => item.dataset.settingsTab === name);
  if (tab) activateTab(tab);
}

function bindSettingsSections(root = document) {
  const tabs = [...root.querySelectorAll("[data-settings-tab]")];
  tabs.forEach((tab, index) => bindTab(tab, index, tabs));
  const selected = tabs.find((tab) => tab.dataset.settingsTab === activeSection)
    || tabs.find((tab) => tab.getAttribute("aria-selected") === "true")
    || tabs[0];
  if (selected) activateTab(selected);
}

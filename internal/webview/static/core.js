const $ = (id) => document.getElementById(id);
// A page is either one workspace (/w/<id>/) or one library (/l/<id>/). Both use
// the same document; only the prefix and the shape of the state differ.
const viewPrefix = window.location.pathname.match(/^\/(?:w|l)\/[^/]+(?=\/|$)/)?.[0] || "";
const isLibraryURL = viewPrefix.startsWith("/l/");
const apiURL = (path, prefix = viewPrefix) => `${prefix}/api/${path}`;
// Vocabulary: 待发布 = still only on this machine, 新增/修改/移除 = what happened to one picture.
const stateNames = {
  committed: "已提交",
  added: "待发布、新增",
  modified: "待发布、修改",
};
const changeNames = { add: "新增", update: "修改", delete: "移除" };
const filters = {
  query: "",
  namespace: "",
  collection: "",
  tag: "",
  directory: "",
  source: "",
  sort: "newest",
};
// Categories and tags live in a long sidebar list. Keep them in small pages so
// the filters stay reachable without turning the sidebar into a scroll well.
const FILTER_PAGE_SIZE = 12;
const filterPages = { collection: 0, tag: 0 };
// Asset IDs are only unique inside one repository, so every identity in the UI
// is the owning workspace plus the asset ID.
const selected = new Set();
const cards = new Map();
const focusOrigins = new WeakMap();
let state = null;
let view = null;
let busy = false;
let currentKey = null;
let deliverySequence = 0;
let uploadFiles = [];
// Estimated stored size per selected file. Keyed by File identity and cleared
// whenever the WebP option or its quality changes.
let uploadEstimates = new Map();
let uploadEstimateSequence = 0;
let confirmOperation = null;
let toastTimer;
let refreshSequence = 0;
let uploadSequence = 0;
let repositories = [];
let branches = [];
let repositoriesLoading = false;
let branchesLoading = false;
let repositoryDialogSequence = 0;
let githubRequestSequence = 0;
let branchRequestSequence = 0;
let readingFiles = false;
let lightboxIndex = 0;
let operationRetry = null;
// Browser authorization always talks to the root server, even when the dialog
// was opened from one workspace. The root CSRF token is therefore cached
// separately from the current view/member tokens.
let rootCSRF = "";
let desktop = null;
let loginSession = null;
let loginPollTimer = null;
let loginPollToken = 0;
let loginPollInFlight = false;
let loginStartPending = false;
let loginGeneration = 0;
let loginCancelRequest = null;
let loginStatusRequest = null;
let loginStartRequest = null;
let loginReopenSucceeded = false;
let loginBusy = false;
let loginAutoAttempted = false;
let loginSuccessHandled = false;
let loginSuccessRefreshed = false;
let loginActionError = "";
let authInstallNotice = "";
let authConfigured = false;
// A large gallery must not build every card up front: each card owns an image,
// listeners and layout. Cards are mounted in bounded batches as the sentinel
// approaches the viewport; filters or a refreshed state restart the window.
const GALLERY_BATCH = 60;
// WebKit keeps decoded pixels for every mounted <img> even when the card is
// offscreen, so a long scrolled gallery retains hundreds of MiB. Keep decoded
// card images only near the viewport; far cards fall back to a tiny blank
// image and reload from the HTTP cache when scrolled back.
const CARD_IMAGE_BLANK =
  "data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7";
const CARD_IMAGE_MARGIN = "800px 0px";
let renderedGalleryCount = 0;
let mountedGalleryCount = 0;
let gallerySignature = "";
let searchTimer;
let galleryMoreObserver = null;
let cardImageObserver = null;
const appearance = { ui_scale: 100, font_scale: 100 };
let appearanceSaving = false;
let appearanceDirty = false;
let fontWheelDelta = 0;
let fontWheelTime = 0;

function applyAppearance() {
  const root = document.documentElement;
  root.style.setProperty("--ui-scale", appearance.ui_scale / 100);
  root.style.setProperty("--font-scale", appearance.font_scale / 100);
  for (const [field, id] of [["ui_scale", "ui-scale"], ["font_scale", "font-scale"]]) {
    $(id).value = appearance[field];
    $(`${id}-value`).value = `${appearance[field]}%`;
    $(id).setAttribute("aria-valuetext", `${appearance[field]}%`);
  }
  hideCursorHint();
}

async function loadAppearance() {
  const saved = await apiRoot("appearance");
  rootCSRF = saved.csrf;
  appearance.ui_scale = saved.ui_scale;
  appearance.font_scale = saved.font_scale;
  applyAppearance();
}

async function persistAppearance() {
  appearanceDirty = true;
  if (appearanceSaving) return;
  appearanceSaving = true;
  clearError("display-error");
  $("display-save-status").textContent = "正在保存…";
  try {
    while (appearanceDirty) {
      appearanceDirty = false;
      const snapshot = { ...appearance };
      const response = await fetch("/api/appearance", {
        method: "POST",
        keepalive: true,
        headers: {
          "Content-Type": "application/json",
          "X-Touko-CSRF": await ensureRootCSRF(),
        },
        body: JSON.stringify(snapshot),
      });
      const data = await response.json();
      if (!response.ok) throw responseError(data, response.status);
    }
    $("display-save-status").textContent = "已保存到本机";
  } catch (error) {
    $("display-save-status").textContent = "当前显示已调整，但未能保存";
    showError("display-error", networkError(error));
    toast("显示设置未能保存；详情见「设置」。");
  } finally {
    appearanceSaving = false;
  }
}

function changeAppearance(field, value) {
  const next = Math.max(75, Math.min(200, Math.round(value / 5) * 5));
  if (appearance[field] === next) return;
  appearance[field] = next;
  applyAppearance();
  void persistAppearance();
}

function resetAppearance() {
  appearance.ui_scale = appearance.font_scale = 100;
  fontWheelDelta = 0;
  applyAppearance();
  void persistAppearance();
}

function zoomKey(event) {
  if (!(event.ctrlKey || event.metaKey) || event.altKey || event.isComposing) return false;
  if (["+", "=", "-"].includes(event.key) || ["NumpadAdd", "NumpadSubtract"].includes(event.code)) {
    event.preventDefault();
    const direction = event.key === "-" || event.code === "NumpadSubtract" ? -1 : 1;
    changeAppearance("ui_scale", appearance.ui_scale + direction * 10);
    return true;
  }
  if (event.key === "0") {
    event.preventDefault();
    resetAppearance();
    return true;
  }
  return false;
}

function zoomFontWheel(event) {
  if (!(event.ctrlKey || event.metaKey) || event.altKey || !event.deltaY || !event.cancelable) return;
  event.preventDefault();
  const delta = event.deltaY * (event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? window.innerHeight : 1);
  if (event.timeStamp - fontWheelTime > 200 || Math.sign(delta) !== Math.sign(fontWheelDelta))
    fontWheelDelta = 0;
  fontWheelTime = event.timeStamp;
  fontWheelDelta += delta;
  const steps = Math.trunc(fontWheelDelta / 50);
  if (!steps) return;
  fontWheelDelta -= steps * 50;
  changeAppearance("font_scale", appearance.font_scale - steps * 5);
}

// --- Settings: appearance plus per-member Cloudflare configuration -------
// Appearance is device-wide; Cloudflare is written to the named workspace.

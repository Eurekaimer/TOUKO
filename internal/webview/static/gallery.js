function counts(field) {
  const result = new Map();
  for (const { asset } of view.assets)
    for (const name of asset[field])
      result.set(name, (result.get(name) || 0) + 1);
  return [...result].sort(([a], [b]) => a.localeCompare(b, "zh-CN"));
}
function ensureFilterPage(kind, entries) {
  const active = kind === "collection" ? filters.collection : filters.tag;
  const index = active ? entries.findIndex(([name]) => name === active) : -1;
  const pages = Math.max(1, Math.ceil(entries.length / FILTER_PAGE_SIZE));
  const page = index >= 0 ? Math.floor(index / FILTER_PAGE_SIZE) : filterPages[kind];
  filterPages[kind] = Math.max(0, Math.min(page, pages - 1));
}
function filterPageItems(kind, entries) {
  const pages = Math.max(1, Math.ceil(entries.length / FILTER_PAGE_SIZE));
  filterPages[kind] = Math.max(0, Math.min(filterPages[kind], pages - 1));
  const start = filterPages[kind] * FILTER_PAGE_SIZE;
  return entries.slice(start, start + FILTER_PAGE_SIZE);
}
function updateFilterPager(kind, total) {
  const pages = Math.max(1, Math.ceil(total / FILTER_PAGE_SIZE));
  const pager = $(`${kind}-pager`);
  if (!pager) return;
  pager.hidden = pages <= 1;
  $(`${kind}-page`).textContent = `第 ${filterPages[kind] + 1} / ${pages} 页`;
  $(`${kind}-prev`).disabled = filterPages[kind] <= 0;
  $(`${kind}-next`).disabled = filterPages[kind] >= pages - 1;
}
function renderCollectionFilters(collections) {
  const target = $("collection-filters");
  target.replaceChildren();
  for (const [name, count] of filterPageItems("collection", collections)) {
    const item = button(
      "",
      `collection-button${filters.collection === name ? " active" : ""}`,
      () => {
        filters.collection = filters.collection === name ? "" : name;
        closeNavigation();
        renderFilters();
        renderGallery();
      },
    );
    item.setAttribute("aria-pressed", String(filters.collection === name));
    const leader = element("span", "ledger-leader");
    leader.setAttribute("aria-hidden", "true");
    item.append(
      icon("folder"),
      element("span", "", name),
      leader,
      element("span", "count", count),
    );
    target.append(item);
  }
  if (!collections.length)
    target.append(element("p", "sidebar-hint", "归档图片后，分类会列在这里。"));
  updateFilterPager("collection", collections.length);
}
function renderTagFilters(tags) {
  const target = $("tag-filters");
  target.replaceChildren();
  for (const [name, count] of filterPageItems("tag", tags)) {
    const item = button(
      name,
      `tag-filter${filters.tag === name ? " active" : ""}`,
      () => {
        filters.tag = filters.tag === name ? "" : name;
        closeNavigation();
        renderFilters();
        renderGallery();
      },
    );
    item.setAttribute("aria-pressed", String(filters.tag === name));
    item.append(element("span", "", count));
    target.append(item);
  }
  if (!tags.length)
    target.append(element("p", "sidebar-hint", "归档图片后，标签会列在这里。"));
  updateFilterPager("tag", tags.length);
}
function renderFilters() {
  const collections = counts("collections");
  const tags = counts("tags");
  ensureFilterPage("collection", collections);
  ensureFilterPage("tag", tags);
  renderCollectionFilters(collections);
  renderTagFilters(tags);
}
function renderFilterPage(kind) {
  if (kind === "collection") renderCollectionFilters(counts("collections"));
  else renderTagFilters(counts("tags"));
}
function assetPath(asset) {
  if (asset.path) return asset.path;
  const hash = asset.object.hash;
  return `objects/${asset.namespace}/sha256/${hash.slice(0, 2)}/${hash.slice(2, 4)}/${hash}.${asset.object.ext}`;
}
function repositoryName(asset) {
  return assetPath(asset).split("/").at(-1);
}
function visibleAssets() {
  if (!view) return [];
  const query = filters.query.trim().toLocaleLowerCase();
  return view.assets
    .filter(
      ({ asset, workspace }) =>
        (!filters.source || workspace === filters.source) &&
        (!filters.namespace || asset.namespace === filters.namespace) &&
        (!filters.directory ||
          (filters.directory === "."
            ? !assetPath(asset).includes("/")
            : assetPath(asset).startsWith(`${filters.directory}/`))) &&
        (!filters.collection ||
          asset.collections.includes(filters.collection)) &&
        (!filters.tag || asset.tags.includes(filters.tag)) &&
        (!query ||
          [
            asset.title,
            asset.original_name,
            assetPath(asset),
            // Content hashes are searched explicitly, not only through the
            // canonical path that happens to contain them.
            asset.object.hash,
            ...asset.tags,
            ...asset.collections,
          ].some((text) => (text || "").toLocaleLowerCase().includes(query))),
    )
    .sort((a, b) => {
      let order;
      if (filters.sort === "title")
        order = a.asset.title.localeCompare(b.asset.title, "zh-CN");
      else if (filters.sort === "oldest")
        order = a.asset.created_at.localeCompare(b.asset.created_at);
      else if (filters.sort === "updated")
        order = b.asset.updated_at.localeCompare(a.asset.updated_at);
      else order = b.asset.created_at.localeCompare(a.asset.created_at);
      return order || keyOf(a).localeCompare(keyOf(b));
    });
}
function assetPrefix(entry) {
  // Library member routes require the library token, not the member token.
  return isLibraryURL ? `${viewPrefix}/w/${entry.workspace}` : viewPrefix;
}
function imageURL(entry, { thumb = false } = {}) {
  return apiURL(`assets/${entry.asset.id}/image${thumb ? "?variant=thumb" : ""}`, assetPrefix(entry));
}
function canCopyReference(entry) {
  const member = memberForAsset(entry);
  return member?.location?.backend === "github" &&
    (!member.location.private || cloudflareReady(member, entry));
}
function preferPublishedLink(member, entry) {
  if (entry.state === "added" && cloudflareReady(member, entry))
    $("url-provider").value = "cloudflare";
}
// A small label follows the pointer while a copy request runs and then reports
// the outcome in place, so the user never has to look away from the picture.
let cursorHint = null;
function showCursorHint(event, text, state = "") {
  if (!cursorHint) {
    cursorHint = element("div", "cursor-hint");
    cursorHint.setAttribute("role", "status");
    cursorHint.setAttribute("aria-live", "polite");
    document.body.append(cursorHint);
  }
  cursorHint.textContent = text;
  cursorHint.className = `cursor-hint ${state}`.trim();
  cursorHint.hidden = false;
  const x = Math.min(event?.clientX ?? window.innerWidth / 2, window.innerWidth - 220);
  const y = Math.min(event?.clientY ?? window.innerHeight / 2, window.innerHeight - 60);
  cursorHint.style.transform = `translate(${Math.max(8, x + 14)}px, ${Math.max(8, y + 16)}px)`;
}
function hideCursorHint(delay = 0) {
  if (!cursorHint) return;
  const node = cursorHint;
  setTimeout(() => {
    if (node === cursorHint) node.hidden = true;
  }, delay);
}
async function copyCardMarkdown(key, event) {
  if (busy) return;
  const entry = viewForKey(key);
  if (!entry) return;
  // Card copies share the detail provider control. Resolve the owning member
  // first so a provider left selected on another member can never be used for
  // a repository that does not offer it.
  const member = memberForAsset(entry);
  configureProviders(member);
  preferPublishedLink(member, entry);
  showCursorHint(event, "正在复制 Markdown…", "pending");
  try {
    const delivered = await copyReference(true, key);
    const published = delivered?.committed;
    showCursorHint(event, published ? "已复制 Markdown" : "已复制 Markdown（尚未发布，提交后才能访问）", "done");
    setTimeout(() => hideCursorHint(), published ? 1600 : 3200);
  } catch (error) {
    showCursorHint(event, `复制失败：${error.message}`, "error");
    setTimeout(() => hideCursorHint(), 4000);
  }
}
function discardCards() {
  if (cardImageObserver) {
    for (const node of cards.values()) cardImageObserver.unobserve(node);
  }
  for (const node of cards.values()) {
    const img = node.querySelector(".card-image");
    if (img) img.removeAttribute("src");
  }
  cards.clear();
}
function syncCardImage(node, visible) {
  const img = node.querySelector(".card-image");
  if (!img) return;
  if (visible) {
    if (img.dataset.unloaded === "1") {
      img.src = img.dataset.src;
      delete img.dataset.unloaded;
    }
  } else if (img.dataset.unloaded !== "1") {
    img.src = CARD_IMAGE_BLANK;
    img.dataset.unloaded = "1";
  }
}
function card(entry) {
  const { asset } = entry;
  const key = keyOf(entry);
  const node = element("article", "asset-card");
  node.dataset.key = key;
  const media = element("div", "card-image-wrap");
  // The picture is a button of its own: one click copies the Markdown reference,
  // and the whole behaviour changes only where no public link can exist.
  const open = element("button", "card-open");
  open.type = "button";
  const copyable = canCopyReference(entry);
  open.setAttribute(
    "aria-label",
    copyable
      ? `单击复制 Markdown，双击查看 ${asset.title || asset.original_name}`
      : `查看 ${asset.title || asset.original_name}`,
  );
  open.addEventListener("click", (event) => {
    event.preventDefault();
    if (copyable) void copyCardMarkdown(key, event);
    else openPreview(key);
  });
  open.addEventListener("dblclick", (event) => {
    event.preventDefault();
    hideCursorHint();
    openPreview(key);
  });
  const img = element("img", "card-image");
  img.alt = asset.title || asset.original_name;
  img.loading = "lazy";
  img.decoding = "async";
  img.dataset.src = imageURL(entry, { thumb: true });
  img.src = img.dataset.src;
  img.addEventListener(
    "error",
    () => {
      const error = element("span", "card-image-error");
      error.append(
        icon("image"),
        element("span", "", "缩略图读取失败，点开可以查看详情"),
      );
      open.replaceChildren(error);
    },
    { once: true },
  );
  open.append(img);
  const select = element("label", "card-select");
  const checkbox = element("input");
  checkbox.type = "checkbox";
  checkbox.setAttribute(
    "aria-label",
    `选择 ${asset.title || asset.original_name}`,
  );
  checkbox.addEventListener("change", () => {
    if (checkbox.checked) selected.add(key);
    else selected.delete(key);
    updateSelectionUI();
  });
  select.append(checkbox);
  media.append(open, select);
  const content = element("div", "card-content");
  // The title always opens the preview, including on a copyable card.
  const title = button(asset.title || asset.original_name, "card-title", () =>
    openPreview(key),
  );
  title.title = asset.title;
  const heading = element("h3", "card-heading");
  heading.append(title);
  const badges = element("div", "card-tags");
  badges.append(element("span", "namespace-chip", asset.namespace));
  // A card says which repository it belongs to whenever the page can hold more
  // than one, so identical titles from two members never look like one picture.
  if (view.members.length > 1) {
    const source = element("span", "card-tag source");
    source.append(icon("branch"), document.createTextNode(memberName(entry.workspace)));
    badges.append(source);
  }
  asset.collections
    .slice(0, 2)
    .forEach((name) =>
      badges.append(element("span", "card-tag collection", name)),
    );
  if (asset.collections.length > 2)
    badges.append(
      element(
        "span",
        "card-tag more",
        `还有 ${asset.collections.length - 2} 个分类`,
      ),
    );
  if (!asset.collections.length)
    badges.append(element("span", "card-tag none", "未分类"));
  // A staged picture gets a kraft slip pinned to the top of its mount: the mat
  // is already kraft paper, and the slip is what says in words which state it
  // is in. Colour alone never carries this.
  let stateSlip;
  if (entry.state !== "committed") {
    stateSlip = element(
      "span",
      `state-chip ${entry.state}`,
      entry.state === "added"
        ? cloudflareReady(memberForAsset(entry), entry) ? "R2 已就绪" : "待发布"
        : "有修改",
    );
  }
  const footer = element("div", "card-footer");
  const dimensions = element("span");
  dimensions.append(
    icon("image"),
    document.createTextNode(`${asset.object.width} × ${asset.object.height}`),
  );
  const added = element("time", "", date(asset.created_at));
  added.dateTime = asset.created_at;
  footer.append(
    dimensions,
    element("span", "", bytes(asset.object.size)),
    added,
  );
  content.append(heading, badges, footer);
  node.append(media, content);
  if (stateSlip) node.append(stateSlip);
  return node;
}
function renderTrail() {
  const trail = $("filter-trail");
  trail.replaceChildren();
  const parts = [];
  if (filters.query) parts.push({ label: `搜索“${filters.query}”`, clear: () => { filters.query = ""; $("search").value = ""; } });
  if (filters.source)
    parts.push({
      label: `来源 ${memberName(filters.source)}`,
      clear: () => { filters.source = ""; if ($("source-filter")) $("source-filter").value = ""; },
    });
  if (filters.namespace)
    parts.push({
      label: `命名空间 ${filters.namespace}`,
      clear: () => { filters.namespace = ""; $("namespace-filter").value = ""; },
    });
  if (filters.directory)
    parts.push({
      label: `路径 ${filters.directory === "." ? "仓库根目录" : filters.directory + "/"}`,
      clear: () => { filters.directory = ""; $("directory-filter").value = ""; },
    });
  if (filters.collection)
    parts.push({ label: `分类 ${filters.collection}`, clear: () => { filters.collection = ""; } });
  if (filters.tag)
    parts.push({ label: `标签 ${filters.tag}`, clear: () => { filters.tag = ""; } });
  trail.hidden = !parts.length;
  if (!parts.length) return;
  trail.append(element("span", "trail-label", "当前筛选"));
  parts.forEach((part, index) => {
    if (index) trail.append(element("span", "trail-sep", "›"));
    const chip = button("", "trail-chip", () => {
      part.clear();
      renderFilters();
      renderGallery();
    });
    chip.append(element("span", "", part.label), icon("close"));
    chip.setAttribute("aria-label", `清除筛选：${part.label}`);
    trail.append(chip);
  });
}
function gallerySignatureFor(views) {
  const heads = view.members?.map((member) => member.head || "").join(",");
  return [
    JSON.stringify(filters),
    views.length,
    heads || view.head || "",
    view.changes.length,
  ].join("|");
}
function updateGalleryMore(views) {
  const wrapper = $("gallery-more-wrap");
  if (!wrapper) return;
  wrapper.hidden = !views.length || renderedGalleryCount >= views.length;
  if (!wrapper.hidden) {
    $("gallery-more").textContent =
      `显示更多（已显示 ${renderedGalleryCount} / ${views.length}）`;
  }
}
function loadMoreGallery() {
  if (!view) return;
  const total = visibleAssets().length;
  if (renderedGalleryCount >= total) return;
  renderedGalleryCount = Math.min(
    renderedGalleryCount + GALLERY_BATCH,
    total,
  );
  renderGallery();
}
function updateSelectionUI() {
  if (!view) return;
  const views = visibleAssets();
  $("gallery").classList.toggle("has-selection", selected.size > 0);
  $("selection-bar").hidden = selected.size === 0;
  $("selected-count").textContent = `已选 ${selected.size} 张`;
  $("remove-selected").disabled = busy || !selected.size;
  const checked = views.filter((entry) => selected.has(keyOf(entry))).length;
  $("select-visible").checked = !!views.length && checked === views.length;
  $("select-visible").indeterminate = checked > 0 && checked < views.length;
  // Only mounted cards need class and checkbox updates; filtering the whole
  // gallery for a single click is what made large selections stall.
  for (const node of $("gallery").children) {
    const key = node.dataset?.key;
    if (!key) continue;
    node.classList.toggle("is-selected", selected.has(key));
    const checkbox = node.querySelector("input[type=checkbox]");
    if (checkbox) checkbox.checked = selected.has(key);
  }
}
function renderGallery() {
  if (!view) return;
  const views = visibleAssets();
  const active = !!(
    filters.query ||
    filters.namespace ||
    filters.collection ||
    filters.tag ||
    filters.directory ||
    filters.source
  );
  $("clear-filters").hidden = !active;
  $("all-assets").classList.toggle("active", !active);
  $("result-count").textContent =
    `${views.length} / ${view.assets.length} 张`;
  renderTrail();
  $("gallery").setAttribute("aria-busy", "false");
  const signature = gallerySignatureFor(views);
  const reset = signature !== gallerySignature;
  if (reset) {
    gallerySignature = signature;
    renderedGalleryCount = 0;
    mountedGalleryCount = 0;
    discardCards();
  }
  renderedGalleryCount = Math.min(
    renderedGalleryCount || GALLERY_BATCH,
    views.length,
  );
  if (!views.length) {
    const empty = element("div", "empty-state");
    empty.append(
      icon("image"),
      element("h3", "", active ? "没有匹配的图片" : "这里还没有图片"),
      element(
        "p",
        "",
        active
          ? "换个关键词试试，或者清除筛选，看全部图片。"
          : "拖入或粘贴图片，加入暂存后点击「提交并发布」。",
      ),
    );
    empty.append(
      button(
        active ? "清除筛选" : firstUsableMember() ? "上传图片" : "连接仓库",
        "button primary",
        active ? resetFilters : () => openUpload(),
      ),
    );
    $("gallery").replaceChildren(empty);
    mountedGalleryCount = 0;
  } else {
    const shown = views.slice(0, renderedGalleryCount);
    const nodes = shown.map((entry) => {
      const key = keyOf(entry);
      let node = cards.get(key);
      if (!node) {
        node = card(entry);
        cards.set(key, node);
        cardImageObserver?.observe(node);
      }
      node.classList.toggle("is-selected", selected.has(key));
      node.classList.toggle("is-staged", entry.state !== "committed");
      node.querySelector("input[type=checkbox]").checked = selected.has(key);
      return node;
    });
    if (reset) {
      $("gallery").replaceChildren(...nodes);
      mountedGalleryCount = nodes.length;
    } else if (nodes.length > mountedGalleryCount) {
      $("gallery").append(...nodes.slice(mountedGalleryCount));
      mountedGalleryCount = nodes.length;
    }
  }
  updateSelectionUI();
  updateGalleryMore(views);
  $("gallery-footer-note").textContent = active
    ? `筛选出 ${views.length} 张图片。`
    : view.changes.length
      ? `有 ${view.changes.length} 项修改只在待发布区，提交后才会写入仓库。`
      : "没有待发布的修改。";
  updateActions();
}

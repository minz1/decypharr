import { byId, cloneTemplate, field } from "#ui/lib/common/dom";
import { cloneRows, fillFields } from "#ui/lib/repair/dom";
import { deliveryText, formatFileSize, formatTimestamp, pageButtons, pageCount } from "#ui/lib/repair/format";
import type { BrokenFile, BrokenView, EntryHealth } from "#ui/lib/repair/types";

const BROKEN_PAGE_SIZE = 25;

const brokenView = (doc: Document): BrokenView => ({
  modal: byId("brokenModal", HTMLDialogElement, doc),
  body: byId("brokenTableBody", HTMLElement, doc),
  empty: byId("noBrokenMessage", HTMLElement, doc),
  bar: byId("brokenPaginationBar", HTMLElement, doc),
  info: byId("brokenPaginationInfo", HTMLElement, doc),
  controls: byId("brokenPaginationControls", HTMLElement, doc),
});

const fileRow = (file: BrokenFile): DocumentFragment => {
  const row = cloneRows("repair-broken-file-row");
  fillFields(row, {
    name: file.fileName,
    reason: file.reason === "" ? "-" : file.reason,
    size: formatFileSize(file.size),
    arr: file.arr === "" ? "-" : file.arr,
    delivery: deliveryText(file.delivery, file.lastError),
  });
  return row;
};

const brokenFiles = (files: readonly BrokenFile[]): Node => {
  if (files.length === 0) {
    const none = document.createElement("div");
    none.classList.add("text-sm", "opacity-60");
    none.textContent = "No broken file details.";
    return none;
  }
  const table = cloneTemplate("repair-broken-files");
  field(table, "rows").replaceChildren(...files.map((file) => fileRow(file)));
  return table;
};

const brokenRow = (entry: EntryHealth): DocumentFragment => {
  const row = cloneRows("repair-broken-row");
  fillFields(row, {
    name: entry.entryName,
    protocol: entry.protocol === "" ? "unknown" : entry.protocol,
    provider: entry.provider === "" ? "-" : entry.provider,
    files: String(entry.fileCount),
    broken: String(entry.brokenCount),
    reason: entry.failureReason === "" ? "-" : entry.failureReason,
    updated: formatTimestamp(entry.updatedAt, "-"),
  });
  const check = field(row, "check");
  Object.assign(check.dataset, { id: entry.itemId, name: entry.entryName });
  check.setAttribute("aria-label", `Check ${entry.entryName} again`);
  field(row, "detail-body").replaceChildren(brokenFiles(entry.brokenFiles));
  return row;
};

const pageButton = (label: string, target: number | undefined, classes: readonly string[]): DocumentFragment => {
  const fragment = cloneTemplate("repair-page-button");
  const button = fragment.querySelector<HTMLElement>("button");
  if (button !== null) {
    button.textContent = label;
    button.classList.add(...classes);
    if (target !== undefined) {
      button.dataset["page"] = String(target);
    }
  }
  return fragment;
};

const renderPagination = (view: BrokenView, total: number, page: number): void => {
  view.bar.classList.toggle("hidden", total === 0);
  if (total === 0) {
    return;
  }
  const start = (page - 1) * BROKEN_PAGE_SIZE + 1;
  view.info.textContent = `Showing ${start}-${Math.min(start + BROKEN_PAGE_SIZE - 1, total)} of ${total}`;
  const totalPages = pageCount(total, BROKEN_PAGE_SIZE);
  view.controls.replaceChildren(
    ...(totalPages <= 1 ? [] : pageButtons(page, totalPages)).map((button) =>
      pageButton(button.label, button.target, [
        ...(button.active ? ["btn-active"] : []),
        ...(button.disabled ? ["btn-disabled"] : []),
      ]),
    ),
  );
};

const renderBrokenPage = (view: BrokenView, entries: readonly EntryHealth[], page: number): void => {
  view.empty.classList.toggle("hidden", entries.length > 0);
  const start = (page - 1) * BROKEN_PAGE_SIZE;
  view.body.replaceChildren(...entries.slice(start, start + BROKEN_PAGE_SIZE).map((entry) => brokenRow(entry)));
  renderPagination(view, entries.length, page);
};

const toggleBrokenRow = (row: HTMLElement): void => {
  const detail = row.nextElementSibling;
  if (!(detail instanceof HTMLElement)) {
    return;
  }
  const hidden = detail.classList.toggle("hidden");
  const caret = row.querySelector<HTMLElement>('[data-field="caret"]');
  if (caret !== null) {
    caret.style.transform = hidden ? "" : "rotate(90deg)";
  }
};

export { BROKEN_PAGE_SIZE, brokenView, renderBrokenPage, toggleBrokenRow };

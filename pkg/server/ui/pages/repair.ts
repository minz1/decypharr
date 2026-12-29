import { bootPage, byId, onAction, onClick } from "#ui/lib/common/dom";
import { checkEntry, openBrokenModal, openRunModal, runNow, stopRun } from "#ui/lib/repair/actions";
import { toggleBrokenRow } from "#ui/lib/repair/broken";
import { goToBrokenPage, loadAll, loadHistory, repairPage } from "#ui/lib/repair/loads";
import type { RepairPage } from "#ui/lib/repair/types";

const bindStatus = (page: RepairPage): void => {
  onClick(page.status.runNow, () => {
    openRunModal(page);
  });
  onClick(page.status.stop, async () => stopRun(page));
  onClick(page.status.viewBroken, () => {
    openBrokenModal(page);
  });
  onClick(byId("refreshHistoryBtn", HTMLButtonElement), async () => loadHistory(page));
};

const bindRunModal = (page: RepairPage): void => {
  onClick(byId("runRepairCancelBtn", HTMLButtonElement), () => {
    page.run.modal.close();
  });
  byId("runRepairForm", HTMLFormElement).addEventListener("submit", (event) => {
    event.preventDefault();
    void runNow(page);
  });
};

const bindBroken = (page: RepairPage): void => {
  onAction(page.broken.body, "click", {
    "toggle-broken": (row) => {
      toggleBrokenRow(row);
    },
    "check-entry": (button) => {
      void checkEntry(page, button.dataset["id"] ?? "", button.dataset["name"] ?? "");
    },
  });
  onAction(page.broken.controls, "click", {
    "broken-page": (button) => {
      goToBrokenPage(page, Number(button.dataset["page"] ?? "0"));
    },
  });
};

bootPage("repair", async () => {
  const page = repairPage(document);
  bindStatus(page);
  bindRunModal(page);
  bindBroken(page);
  await loadAll(page);
});

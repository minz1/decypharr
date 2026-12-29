import { describeError } from "#ui/lib/common/errors";
import { fetcher } from "#ui/lib/common/http";
import { createToast } from "#ui/lib/common/toast";
import { failureMessage, parseEntry, runRequest } from "#ui/lib/repair/api";
import { loadBroken, loadStatus } from "#ui/lib/repair/loads";
import { chosenProtocol } from "#ui/lib/repair/modals";
import type { RepairPage } from "#ui/lib/repair/types";

const post = async (endpoint: string, init: RequestInit): Promise<string> => {
  const response = await fetcher(endpoint, init);
  const body = await response.text();
  if (!response.ok) {
    throw new Error(failureMessage(body, response.status));
  }
  return body;
};

const openRunModal = (page: RepairPage): void => {
  page.run.protocolAll.checked = true;
  page.run.modal.showModal();
};

const openBrokenModal = (page: RepairPage): void => {
  void loadBroken(page);
  page.broken.modal.showModal();
};

const runNow = async (page: RepairPage): Promise<void> => {
  page.run.submit.disabled = true;
  try {
    await post("/api/repair/run", runRequest(chosenProtocol(page.run)));
    page.run.modal.close();
    createToast("Repair run started", "success");
    await loadStatus(page);
  } catch (error) {
    createToast(`Run failed: ${describeError(error)}`, "error");
  } finally {
    page.run.submit.disabled = false;
  }
};

const stopRun = async (page: RepairPage): Promise<void> => {
  try {
    await post("/api/repair/stop", { method: "POST" });
    createToast("Stop requested", "info");
    await loadStatus(page);
  } catch (error) {
    createToast(`Stop failed: ${describeError(error)}`, "error");
  }
};

const checkEntry = async (page: RepairPage, id: string, name: string): Promise<void> => {
  try {
    const body = await post(`/api/repair/health/${encodeURIComponent(id)}/check`, { method: "POST" });
    const entry = parseEntry(JSON.parse(body));
    createToast(`${name} is ${entry.status}`, entry.status === "healthy" ? "success" : "warning");
    await Promise.all([loadBroken(page), loadStatus(page)]);
  } catch (error) {
    createToast(`Check failed: ${describeError(error)}`, "error");
  }
};

export { checkEntry, openBrokenModal, openRunModal, runNow, stopRun };

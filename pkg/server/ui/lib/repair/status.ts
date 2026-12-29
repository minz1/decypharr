import { byId, cloneTemplate, field } from "#ui/lib/common/dom";
import { formatTimestamp, healthColor } from "#ui/lib/repair/format";
import type { RepairStatus, StatusView } from "#ui/lib/repair/types";

const HEALTH_ORDER = ["healthy", "broken"] as const;

const statusView = (doc: Document): StatusView => ({
  line: byId("repairStatusLine", HTMLElement, doc),
  runNow: byId("runNowBtn", HTMLButtonElement, doc),
  stop: byId("stopRunBtn", HTMLButtonElement, doc),
  viewBroken: byId("viewBrokenBtn", HTMLButtonElement, doc),
  brokenBadge: byId("brokenCountBadge", HTMLElement, doc),
  brokenModalCount: byId("brokenModalCount", HTMLElement, doc),
  panel: byId("activeRunPanel", HTMLElement, doc),
  stage: byId("activeRunStage", HTMLElement, doc),
  runId: byId("activeRunIdText", HTMLElement, doc),
  started: byId("activeRunStarted", HTMLElement, doc),
  grid: byId("healthCountsGrid", HTMLElement, doc),
});

const countOf = (counts: Readonly<Record<string, number>>, key: string): number =>
  Object.hasOwn(counts, key) ? (counts[key] ?? 0) : 0;

const renderBrokenCount = (view: StatusView, broken: number): void => {
  view.brokenBadge.textContent = String(broken);
  view.brokenBadge.classList.toggle("hidden", broken === 0);
  view.brokenModalCount.textContent = String(broken);
};

const healthCard = (key: string, count: number): DocumentFragment => {
  const card = cloneTemplate("repair-health-card");
  field(card, "label").textContent = key;
  field(card, "value").textContent = String(count);
  const colour = healthColor(key);
  if (colour !== "") {
    field(card, "value").classList.add(colour);
  }
  return card;
};

const statusLine = (status: RepairStatus): string =>
  status.enabled
    ? `Scheduled repair is on: the library is checked every ${status.interval}.`
    : "Scheduled repair is off. Turn it on in Settings → Repair, or run a check now.";

const renderRunHeader = (view: StatusView, [stage, id, started]: readonly [string, string, string]): void => {
  view.stage.textContent = stage;
  view.runId.textContent = id;
  view.started.textContent = started;
};

const renderActiveRun = (view: StatusView, status: RepairStatus): void => {
  const run = status.activeRun;
  view.stop.disabled = run === undefined;
  view.runNow.disabled = run !== undefined;
  view.panel.classList.toggle("hidden", run === undefined);
  if (run === undefined) {
    renderRunHeader(view, ["-", "-", "-"]);
    return;
  }
  renderRunHeader(view, [
    run.stage === "" ? "running" : run.stage,
    run.id === "" ? "-" : run.id,
    formatTimestamp(run.startedAt, "-"),
  ]);
};

const renderStatus = (view: StatusView, status: RepairStatus): void => {
  const broken = countOf(status.healthCounts, "broken");
  view.line.textContent = statusLine(status);
  renderBrokenCount(view, broken);
  view.viewBroken.disabled = broken === 0;
  renderActiveRun(view, status);
  view.grid.replaceChildren(...HEALTH_ORDER.map((key) => healthCard(key, countOf(status.healthCounts, key))));
};

export { renderBrokenCount, renderStatus, statusView };

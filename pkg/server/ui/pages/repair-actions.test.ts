import { describe, expect, it } from "vitest";

import { click, mutations } from "#ui/lib/testing/api";
import { element } from "#ui/lib/testing/dom";
import { bootRepair } from "#ui/lib/testing/repair";
import { toasts } from "#ui/lib/testing/toast";

const runModal = (): HTMLDialogElement => element("#runRepairModal", HTMLDialogElement);

const submitRun = async (): Promise<void> => {
  await click("#runNowBtn");
  element("#runProtocolNZB", HTMLInputElement).checked = true;
  element("#runRepairSubmitBtn", HTMLButtonElement).click();
  await click("#runRepairSubmitBtn");
};

describe("the run modal", () => {
  it("opens with every protocol chosen and closes with Cancel", async () => {
    await bootRepair();
    element("#runProtocolNZB", HTMLInputElement).checked = true;
    await click("#runNowBtn");
    const opened = [runModal().open, element("#runProtocolAll", HTMLInputElement).checked];
    await click("#runRepairCancelBtn");

    expect([...opened, runModal().open]).toStrictEqual([true, true, false]);
  });
});

describe("running a repair", () => {
  it("posts the protocol once and reports the start", async () => {
    const requests = await bootRepair({ "POST /api/repair/run": () => Response.json({ run_id: "r" }) });
    await submitRun();

    expect({
      posted: mutations(requests),
      open: runModal().open,
      toasts: toasts("success"),
      statusLoads: requests.filter((request) => request.url === "/api/repair/status").length,
      submitDisabled: element("#runRepairSubmitBtn", HTMLButtonElement).disabled,
    }).toStrictEqual({
      posted: [{ url: "/api/repair/run", method: "POST", body: '{"protocol":"nzb"}' }],
      open: false,
      toasts: ["Repair run started"],
      statusLoads: 2,
      submitDisabled: false,
    });
  });

  it("reports a refused run and keeps the modal open", async () => {
    await bootRepair({
      "POST /api/repair/run": () => Response.json({ error: "a repair run is already running" }, { status: 409 }),
    });
    await submitRun();

    expect({ toasts: toasts("error"), open: runModal().open }).toStrictEqual({
      toasts: ["Run failed: a repair run is already running"],
      open: true,
    });
  });
});

const stopWith = async (status: number): Promise<Awaited<ReturnType<typeof bootRepair>>> => {
  const requests = await bootRepair({ "POST /api/repair/stop": () => new Response("", { status }) });
  element("#stopRunBtn", HTMLButtonElement).disabled = false;
  await click("#stopRunBtn");
  return requests;
};

describe("stopping a run", () => {
  it("asks the server", async () => {
    const requests = await stopWith(200);

    expect({ posted: mutations(requests), toasts: toasts("info") }).toStrictEqual({
      posted: [{ url: "/api/repair/stop", method: "POST", body: "" }],
      toasts: ["Stop requested"],
    });
  });

  it("reports a refusal", async () => {
    await stopWith(409);

    expect(toasts("error")).toStrictEqual(["Stop failed: HTTP 409"]);
  });
});

describe("the run history", () => {
  it("reloads on refresh", async () => {
    const requests = await bootRepair();
    await click("#refreshHistoryBtn");

    expect(requests.at(-1)?.url).toBe("/api/repair/runs");
  });
});

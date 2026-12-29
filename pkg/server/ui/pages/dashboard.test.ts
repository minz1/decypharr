import { describe, expect, it, vi } from "vitest";

import { bootDashboard, cellText, page, torrent, twoTorrents, waitForRows } from "#ui/lib/testing/dashboard";
import { element } from "#ui/lib/testing/dom";
import { toasts, waitForAnyToast } from "#ui/lib/testing/toast";
import { XSS } from "#ui/lib/testing/xss";

const hangs = async (): Promise<Response> => Promise.withResolvers<Response>().promise;

describe("the dashboard's deadlines", () => {
  it("show what a waiting grab waits for, the ordinary deadline, and nothing for none", async () => {
    const due = "2026-11-20T10:00:00Z";
    await bootDashboard(() =>
      page([
        { ...torrent("aaaaaaaaaaaa", "Waiting"), deadline: { event: "link_wait_expired", due, waiting_for: "links" } },
        { ...torrent("cccccccccccc", "Pending"), deadline: { event: "pending_deadline", due } },
        torrent("bbbbbbbbbbbb", "Plain"),
      ]),
    );
    await waitForRows(3);

    expect([cellText(0, "deadline"), cellText(1, "deadline"), cellText(2, "deadline")]).toStrictEqual([
      `waiting for a fresh answer from realdebrid (gives up ${new Date(due).toLocaleString()})`,
      `pending_deadline at ${new Date(due).toLocaleString()}`,
      "",
    ]);
  });
});

describe("the dashboard's retry reason", () => {
  it("shows while a grab waits to be tried again, and not once it moves on", async () => {
    const error = "usenet parse failed: connection reset";
    await bootDashboard(() =>
      page([
        { ...torrent("aaaaaaaaaaaa", "Waiting"), phase: "throttled", last_error: error },
        { ...torrent("bbbbbbbbbbbb", "Moving"), last_error: error },
        { ...torrent("cccccccccccc", "Full"), phase: "throttled" },
      ]),
    );
    await waitForRows(3);

    expect([cellText(0, "retry"), cellText(1, "retry"), cellText(2, "retry")]).toStrictEqual([error, "", ""]);
  });
});

describe("the dashboard's rows", () => {
  it("render the queue, with names as text", async () => {
    await bootDashboard(twoTorrents);
    await waitForRows(2);

    expect({
      img: document.querySelectorAll("#torrentsList img").length,
      cells: ["name", "hash", "size", "percent", "speed", "state", "protocol", "seeds"].map((name) =>
        cellText(0, name),
      ),
      category: cellText(1, "category"),
    }).toStrictEqual({
      img: 0,
      cells: [XSS, "aaaaaaaa...", "1 GB", "50%", "2 KB/s", "Downloading", "Torrent", "0"],
      category: "radarr",
    });
  });

  it("fill the category filter and the page summary", async () => {
    await bootDashboard(twoTorrents);
    await waitForRows(2);

    expect({
      info: element("#paginationInfo", HTMLElement).textContent,
      categories: [...element("#categoryFilter", HTMLSelectElement).options].map((option) => option.value),
    }).toStrictEqual({ info: "Showing 1-2 of 2 items", categories: ["", "sonarr", "radarr"] });
  });

  it("give way to the empty state when the queue is empty", async () => {
    await bootDashboard(() => page([]));
    await vi.waitFor(() => {
      expect(element("#paginationInfo", HTMLElement).textContent).toBe("No items found");
    });

    expect({
      empty: element("#emptyState", HTMLElement).classList.contains("hidden"),
      table: element("#torrentsList", HTMLElement).closest(".card")?.classList.contains("hidden"),
    }).toStrictEqual({ empty: false, table: true });
  });
});

describe("loading the dashboard", () => {
  it("asks under the URL base", async () => {
    const requests = await bootDashboard(twoTorrents, { fixture: "index@base" });
    await waitForRows(2);

    expect(requests.map((request) => request.url)).toStrictEqual([
      "/decypharr/api/torrents?page=1&limit=20&sort_by=added_on&sort_order=desc",
    ]);
  });

  it("reports a failed load as a toast and re-enables refresh", async () => {
    await bootDashboard(() => new Response("queue unavailable", { status: 500 }));
    await waitForAnyToast();

    expect({ toasts: toasts(), refresh: element("#refreshBtn", HTMLButtonElement).disabled }).toStrictEqual({
      toasts: ["Error loading items: Failed to fetch items"],
      refresh: false,
    });
  });

  it("reports a malformed response as a toast", async () => {
    await bootDashboard(() => new Response("{not json", { status: 200 }));
    await waitForAnyToast();

    expect(toasts()).toStrictEqual(["Error loading items: response is not JSON"]);
  });

  it("names a missing element in a toast", async () => {
    await bootDashboard(twoTorrents, {
      prepare: () => {
        document.querySelector("#refreshBtn")?.remove();
      },
    });
    await waitForAnyToast();

    expect(toasts()).toStrictEqual(["dashboard: missing #refreshBtn"]);
  });
});

describe("refreshing the dashboard", () => {
  it("keeps refresh disabled while a load is running", async () => {
    const requests = await bootDashboard(hangs);
    const refresh = element("#refreshBtn", HTMLButtonElement);
    refresh.click();
    refresh.click();

    expect({ disabled: refresh.disabled, requests: requests.length }).toStrictEqual({ disabled: true, requests: 1 });
  });

  it("reloads when refresh is clicked", async () => {
    const requests = await bootDashboard(twoTorrents);
    await waitForRows(2);
    element("#refreshBtn", HTMLButtonElement).click();

    expect(requests).toHaveLength(2);
  });

  it("polls every ten seconds", async () => {
    const requests = await bootDashboard(twoTorrents);
    await waitForRows(2);
    const loaded = requests.length;
    await vi.advanceTimersByTimeAsync(10_000);

    expect([loaded, requests.length]).toStrictEqual([1, 2]);
  });
});

describe("polling while hidden", () => {
  it("skips the poll while the page is hidden and resumes when it shows", async () => {
    const requests = await bootDashboard(twoTorrents);
    await waitForRows(2);
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    await vi.advanceTimersByTimeAsync(10_000);
    const hidden = requests.length;
    visibility.mockReturnValue("visible");
    await vi.advanceTimersByTimeAsync(10_000);

    expect([hidden, requests.length]).toStrictEqual([1, 2]);
  });
});

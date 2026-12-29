import { describe, expect, inject, it } from "vitest";

import { asArray, asRecord, str } from "#ui/lib/common/json";
import {
  createDashboardState,
  deleteSelectedURL,
  deleteTorrentURL,
  parseSort,
  parseTorrentPage,
  progressColor,
  protocolBadge,
  stateBadge,
  torrentsURL,
} from "#ui/lib/dashboard/model";
import { loadFixture } from "#ui/lib/testing/fixture";

const torrent = {
  id: "g1",
  info_hash: "abcdef0123456789",
  name: "Show.S01",
  size: 2048,
  progress: 0.5,
  category: "sonarr",
  protocol: "torrent",
  active_provider: "realdebrid",
  phase: "provider",
  label: "Downloading",
};

describe("the torrent page parser", () => {
  it("reads the page the queue API returns", () => {
    expect(
      parseTorrentPage({ torrents: [torrent], total: 41, total_pages: 3, categories: ["sonarr", "radarr"] }),
    ).toStrictEqual({
      torrents: [
        {
          id: "g1",
          infoHash: "abcdef0123456789",
          name: "Show.S01",
          size: 2048,
          progress: 0.5,
          category: "sonarr",
          protocol: "torrent",
          activeProvider: "realdebrid",
          phase: "provider",
          label: "Downloading",
          bad: false,
        },
      ],
      total: 41,
      totalPages: 3,
      categories: ["sonarr", "radarr"],
    });
  });

  it("treats null lists and absent counts as empty", () => {
    expect(parseTorrentPage(JSON.parse('{"torrents":null,"categories":null}'))).toStrictEqual({
      torrents: [],
      total: 0,
      totalPages: 0,
      categories: [],
    });
  });

  it("reads why a grab failed and that its files are broken", () => {
    const [parsed] = parseTorrentPage({ torrents: [{ ...torrent, failure_reason: "gone", bad: true }] }).torrents;

    expect([parsed?.failureReason, parsed?.bad]).toStrictEqual(["gone", true]);
  });

  it("rejects a torrent without a hash", () => {
    expect(() => parseTorrentPage({ torrents: [{ id: "g1", name: "x" }] })).toThrow("info_hash: expected a string");
  });

  it("rejects a body that is not an object", () => {
    expect(() => parseTorrentPage([])).toThrow("torrents response: expected an object");
  });
});

describe("the sort selector parser", () => {
  it("reads the suffix as the order", () => {
    expect([parseSort("name_asc"), parseSort("size_desc"), parseSort("added_on")]).toStrictEqual([
      { sortBy: "name", sortOrder: "asc" },
      { sortBy: "size", sortOrder: "desc" },
      { sortBy: "added_on", sortOrder: "desc" },
    ]);
  });
});

describe("the torrents URL", () => {
  it("asks for the first page by date added, newest first", () => {
    expect(torrentsURL(createDashboardState())).toBe("/api/torrents?page=1&limit=20&sort_by=added_on&sort_order=desc");
  });

  it("adds search, category and state only when set", () => {
    const state = { ...createDashboardState(), page: 2, search: "a b&c", category: "sonarr", stateFilter: "error" };

    expect(torrentsURL(state)).toBe(
      "/api/torrents?page=2&limit=20&sort_by=added_on&sort_order=desc&search=a+b%26c&category=sonarr&state=error",
    );
  });
});

describe("delete URLs", () => {
  it("deletes one grab by its id", () => {
    expect([deleteTorrentURL("abc", false), deleteTorrentURL("a/c", true)]).toStrictEqual([
      "/api/torrents/abc?removeFromLibrary=false",
      "/api/torrents/a%2Fc?removeFromLibrary=true",
    ]);
  });

  it("deletes the selection by comma-joined ids", () => {
    expect(deleteSelectedURL(["a", "b"], true)).toBe("/api/torrents?ids=a,b&removeFromLibrary=true");
  });
});

describe("badges", () => {
  it("colours progress by how far it got", () => {
    expect([progressColor(100), progressColor(10), progressColor(50), progressColor(80)]).toStrictEqual([
      "progress-success",
      "progress-error",
      "progress-warning",
      "progress-info",
    ]);
  });

  it("shows the server label under the class of the phase, and a neutral one for an unknown phase", () => {
    expect([stateBadge("complete", "Completed"), stateBadge("later", "Later")]).toStrictEqual([
      { className: "badge-success", text: "Completed" },
      { className: "badge-ghost", text: "Later" },
    ]);
  });

  it("names the protocol, with Unknown for none", () => {
    expect([protocolBadge("nzb"), protocolBadge("")]).toStrictEqual([
      { className: "badge-secondary", icon: "bi-newspaper", text: "Usenet" },
      { className: "badge-ghost", icon: "bi-question-circle", text: "Unknown" },
    ]);
  });
});

const phaseRows = (): { phase: string; label: string }[] =>
  asArray(inject("phases"), "phases").map((row) => {
    const record = asRecord(row, "phase row");
    return { phase: str(record, "phase"), label: str(record, "label") };
  });

describe("dashboard badges cover every phase", () => {
  it("gives each phase a class and shows its label", () => {
    for (const row of phaseRows()) {
      const badge = stateBadge(row.phase, row.label);

      expect([row.phase, badge.className]).not.toContain("badge-ghost");
      expect(badge.text).toBe(row.label);
    }
  });

  it("offers exactly the phases in the state filter", () => {
    loadFixture("index");
    const values = [...document.querySelectorAll<HTMLOptionElement>("#stateFilter option")].map((option) => [
      option.value,
      option.textContent.trim(),
    ]);

    expect(values).toStrictEqual([["", "All States"], ...phaseRows().map((row) => [row.phase, row.label])]);
  });
});

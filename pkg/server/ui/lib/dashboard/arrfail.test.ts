import { describe, expect, it } from "vitest";

import { arrFailText, parseTorrentPage, stalledText } from "#ui/lib/dashboard/model";

const torrent = {
  id: "g1",
  info_hash: "abcdef0123456789",
  name: "Show.S01",
  size: 2048,
  progress: 0.5,
  phase: "failed",
  label: "Failed",
};

const retry = "2026-11-20T10:00:00Z";

describe("the Arr fail report", () => {
  it("reads the arr_fail object, and leaves the field off when the API omits it", () => {
    const [shown, bare] = parseTorrentPage({
      torrents: [
        {
          ...torrent,
          arr_fail: { state: "pending", arr: "sonarr", attempts: 2, last_error: "boom", next_retry: retry },
        },
        torrent,
      ],
    }).torrents;

    expect(shown?.arrFail).toStrictEqual({
      state: "pending",
      arr: "sonarr",
      attempts: 2,
      lastError: "boom",
      nextRetry: retry,
    });
    expect(bare).not.toHaveProperty("arrFail");
  });

  it("says how each report went", () => {
    expect([
      arrFailText({ state: "pending", arr: "sonarr", attempts: 0, nextRetry: retry }),
      arrFailText({ state: "pending", arr: "sonarr", attempts: 1, lastError: "boom", nextRetry: retry }),
      arrFailText({ state: "running", arr: "sonarr", attempts: 1 }),
      arrFailText({ state: "done", arr: "sonarr", attempts: 1 }),
      arrFailText({ state: "dead", arr: "sonarr", attempts: 9, lastError: "boom" }),
      arrFailText({ state: "cancelled", arr: "sonarr", attempts: 0 }),
      arrFailText(parseTorrentPage({ torrents: [torrent] }).torrents[0]?.arrFail),
    ]).toStrictEqual([
      "telling sonarr",
      `telling sonarr (boom; retry ${new Date(retry).toLocaleTimeString()})`,
      "telling sonarr",
      "told sonarr",
      "could not tell sonarr (boom)",
      "did not tell sonarr",
      "",
    ]);
  });
});

describe("a stalled grab", () => {
  it("says since when, and nothing while it moves", () => {
    const [stalled, moving] = parseTorrentPage({ torrents: [{ ...torrent, stalled_since: retry }, torrent] }).torrents;

    expect([stalledText(stalled?.stalledSince), stalledText(moving?.stalledSince)]).toStrictEqual([
      `no progress since ${new Date(retry).toLocaleString()}`,
      "",
    ]);
  });
});

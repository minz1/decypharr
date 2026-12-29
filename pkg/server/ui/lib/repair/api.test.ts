import { describe, expect, it } from "vitest";

import { failureMessage, parseEntries, parseRepairStatus, parseRuns, runRequest } from "#ui/lib/repair/api";

const parsed = (text: string): unknown => JSON.parse(text);

const ZERO_STATS = { checked: 0, broken: 0, missing: 0, unknown: 0, recovered: 0, switched: 0 };

describe("the repair status", () => {
  it("reads an idle status", () => {
    expect(
      parseRepairStatus(parsed('{"enabled":false,"active_run":null,"health_counts":{"broken":2,"healthy":5}}')),
    ).toStrictEqual({
      enabled: false,
      interval: "",
      activeRun: undefined,
      healthCounts: { broken: 2, healthy: 5 },
    });
  });

  it("reads an active run", () => {
    const status = parseRepairStatus(
      parsed(
        '{"enabled":true,"interval":"24h","health_counts":null,' +
          '"active_run":{"id":"r1","stage":"probing","started_at":"2026-01-02T03:00:00Z"}}',
      ),
    );

    expect(status).toStrictEqual({
      enabled: true,
      interval: "24h",
      healthCounts: {},
      activeRun: { id: "r1", stage: "probing", startedAt: "2026-01-02T03:00:00Z" },
    });
  });

  it("rejects a count that is not a number", () => {
    expect(() => parseRepairStatus(parsed('{"health_counts":{"broken":"2"}}'))).toThrow("broken: expected a number");
  });
});

describe("the run history", () => {
  it("reads each run, defaulting what is missing", () => {
    expect(
      parseRuns(
        parsed(
          '[{"id":"a","trigger":"manual","status":"completed","started_at":"s","completed_at":"c",' +
            '"stats":{"checked":3},"tripped":["rd"],"error":"boom"},{}]',
        ),
      ),
    ).toStrictEqual([
      {
        trigger: "manual",
        status: "completed",
        startedAt: "s",
        completedAt: "c",
        stats: { ...ZERO_STATS, checked: 3 },
        tripped: ["rd"],
        error: "boom",
      },
      { trigger: "", status: "", startedAt: "", completedAt: "", stats: ZERO_STATS, tripped: [], error: "" },
    ]);
  });

  it("reads null as no runs", () => {
    expect(parseRuns(parsed("null"))).toStrictEqual([]);
  });

  it("rejects an object", () => {
    expect(() => parseRuns(parsed("{}"))).toThrow("runs: expected an array");
  });
});

describe("a broken entry", () => {
  it("reads an entry and its files", () => {
    expect(
      parseEntries(
        parsed(
          '[{"entry_name":"Show.S01","item_id":"i","protocol":"torrent","provider":"rd","status":"broken",' +
            '"file_count":4,"broken_count":2,"failure_reason":"missing","updated_at":"u",' +
            '"broken_files":[{"file_name":"e1.mkv","reason":"404","size":2048,"arr":"sonarr",' +
            '"delivery":"dead","last_error":"refused"}]}]',
        ),
      ),
    ).toStrictEqual([
      {
        entryName: "Show.S01",
        itemId: "i",
        protocol: "torrent",
        provider: "rd",
        status: "broken",
        fileCount: 4,
        brokenCount: 2,
        failureReason: "missing",
        updatedAt: "u",
        brokenFiles: [
          { fileName: "e1.mkv", reason: "404", size: 2048, arr: "sonarr", delivery: "dead", lastError: "refused" },
        ],
      },
    ]);
  });

  it("counts the broken files when broken_count is missing", () => {
    expect(parseEntries(parsed('[{"entry_name":"a","broken_files":[{},{}]}]'))[0]?.brokenCount).toBe(2);
  });

  it("reads null as no entries", () => {
    expect(parseEntries(parsed("null"))).toStrictEqual([]);
  });
});

describe("a run request", () => {
  it("names the protocol", () => {
    expect(runRequest("nzb")).toStrictEqual({ method: "POST", body: '{"protocol":"nzb"}' });
  });
});

describe("the failure message", () => {
  it.each([
    ['{"error":"no arr"}', "no arr"],
    ["plain text", "plain text"],
    ['{"error":""}', '{"error":""}'],
    ['{"other":1}', '{"other":1}'],
    ["", "HTTP 503"],
  ])("of %j is %j", (text, message) => {
    expect(failureMessage(text, 503)).toBe(message);
  });
});

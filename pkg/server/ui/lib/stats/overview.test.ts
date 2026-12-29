import { describe, expect, it } from "vitest";

import { ShapeError } from "#ui/lib/common/json";
import { overviewTexts, parseOverview } from "#ui/lib/stats/overview";

const system = {
  memory_used: "40.00MB",
  process_rss_mb: "120.50MB",
  heap_alloc_mb: "12.00MB",
  heap_inuse_mb: "14.00MB",
  heap_released_mb: "3.00MB",
  sys_mb: "43.00MB",
  gc_cycles: 1234,
  goroutines: 56,
  num_cpu: 8,
  os: "linux",
  arch: "amd64",
  go_version: "go1.27.3",
  uptime_seconds: 3725,
  uptime: "1h2m5s",
  start_time: "2026-10-26 06:00:00",
};

const snapshot = (overrides: Record<string, unknown> = {}): Record<string, unknown> => ({
  system,
  storage: { db_size: 1536, total_entries: 12_345 },
  queue: { pending: 7, active: 1 },
  repair: { enabled: false, health: { healthy: 4, broken: 1 } },
  ...overrides,
});

const texts = (overrides: Record<string, unknown> = {}): Record<string, string> => {
  const overview = parseOverview(snapshot(overrides));
  return Object.fromEntries(overviewTexts(overview));
};

const parsedValue = (json: string): unknown => JSON.parse(json);

describe("the system overview", () => {
  it("shows the process memory and the runtime figures", () => {
    expect(texts()).toMatchObject({
      uptime: "1h 2m 5s",
      "start-time": "Started: 2026-10-26 06:00:00",
      "memory-label": "Process Memory (RSS)",
      "memory-used": "120.50MB",
      "heap-alloc": "Heap: 12.00MB · Released: 3.00MB",
      "runtime-memory": "Go runtime: 40.00MB",
      goroutines: "56",
      "gc-cycles": `GC: ${(1234).toLocaleString()} cycles`,
      "num-cpu": "8",
      arch: "amd64",
      os: "linux",
      "go-version": "go1.27.3",
    });
  });

  it("falls back to the Go runtime memory and dashes when fields are missing", () => {
    expect(texts({ system: { memory_used: "40.00MB" } })).toMatchObject({
      uptime: "-",
      "start-time": "Started: -",
      "memory-label": "Go Runtime Memory",
      "memory-used": "40.00MB",
      "heap-alloc": "Heap: - · Released: -",
      goroutines: "0",
      "gc-cycles": "GC: 0 cycles",
      "num-cpu": "-",
      arch: "-",
      os: "-",
      "go-version": "-",
    });
  });

  it("shows a dash for memory when the system section is missing", () => {
    expect(texts({ system: undefined })).toMatchObject({ "memory-used": "-", "runtime-memory": "Go runtime: -" });
  });
});

describe("the library cards", () => {
  it("shows storage, queue and repair counts", () => {
    expect(texts()).toMatchObject({
      "db-size": "1.5 KB",
      "total-entries": (12_345).toLocaleString(),
      "queue-pending": "7",
      "repair-healthy": "4",
      "repair-broken": "1",
      "repair-state": "Manual",
      "repair-last-run": "No check since the last restart",
    });
  });

  it.each([
    ["", "Last check"],
    ["database is locked", "Last check failed"],
  ])("dates the last repair run with error %j", (last_error, label) => {
    const last_run = "2026-10-26T06:00:00Z";

    expect(texts({ repair: { enabled: true, health: {}, last_run, last_error } })).toMatchObject({
      "repair-healthy": "0",
      "repair-state": "Scheduled",
      "repair-last-run": `${label}: ${new Date(last_run).toLocaleString()}`,
    });
  });

  it("leaves a card alone when its section is missing", () => {
    const shown = texts({ storage: parsedValue("null"), queue: undefined, repair: undefined });

    expect(["db-size", "total-entries", "queue-pending", "repair-broken"].filter((id) => id in shown)).toStrictEqual(
      [],
    );
  });
});

describe("a malformed overview", () => {
  it("throws a shape error", () => {
    expect(() => parseOverview(snapshot({ system: { goroutines: "many" } }))).toThrow(ShapeError);
    expect(() => parseOverview(snapshot({ repair: { health: { broken: "x" } } }))).toThrow(ShapeError);
  });
});

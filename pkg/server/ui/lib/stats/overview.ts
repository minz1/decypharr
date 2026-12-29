import { byId } from "#ui/lib/common/dom";
import { formatBytes, orElse } from "#ui/lib/common/format";
import { numOrZero, optBool, strOrEmpty } from "#ui/lib/common/json";
import { formatNumber, formatUptime } from "#ui/lib/stats/format";
import { optRecord, recordOrEmpty } from "#ui/lib/stats/read";

interface SystemStats {
  uptimeSeconds: number;
  startTime: string;
  processRSS: string;
  memoryUsed: string;
  heapAlloc: string;
  heapReleased: string;
  goroutines: number;
  gcCycles: number;
  numCPU: number;
  arch: string;
  os: string;
  goVersion: string;
}

interface StorageStats {
  dbSize: number;
  totalEntries: number;
}

interface RepairStats {
  enabled: boolean;
  healthy: number;
  broken: number;
  lastRun: string;
  lastError: string;
}

interface Overview {
  system: SystemStats;
  storage: StorageStats | undefined;
  queuePending: number | undefined;
  repair: RepairStats | undefined;
}

const OVERVIEW_IDS = [
  "uptime",
  "start-time",
  "memory-label",
  "memory-used",
  "heap-alloc",
  "runtime-memory",
  "goroutines",
  "gc-cycles",
  "num-cpu",
  "arch",
  "os",
  "go-version",
  "db-size",
  "total-entries",
  "queue-pending",
  "repair-healthy",
  "repair-broken",
  "repair-state",
  "repair-last-run",
] as const;

type OverviewId = (typeof OVERVIEW_IDS)[number];

type Entry = readonly [OverviewId, string];

const parseSystem = (record: Record<string, unknown>): SystemStats => ({
  uptimeSeconds: numOrZero(record, "uptime_seconds"),
  startTime: strOrEmpty(record, "start_time"),
  processRSS: strOrEmpty(record, "process_rss_mb"),
  memoryUsed: strOrEmpty(record, "memory_used"),
  heapAlloc: strOrEmpty(record, "heap_alloc_mb"),
  heapReleased: strOrEmpty(record, "heap_released_mb"),
  goroutines: numOrZero(record, "goroutines"),
  gcCycles: numOrZero(record, "gc_cycles"),
  numCPU: numOrZero(record, "num_cpu"),
  arch: strOrEmpty(record, "arch"),
  os: strOrEmpty(record, "os"),
  goVersion: strOrEmpty(record, "go_version"),
});

const parseStorage = (record: Record<string, unknown> | undefined): StorageStats | undefined =>
  record && { dbSize: numOrZero(record, "db_size"), totalEntries: numOrZero(record, "total_entries") };

const parseRepair = (record: Record<string, unknown> | undefined): RepairStats | undefined => {
  const health = record && recordOrEmpty(record, "health");
  return (
    health && {
      enabled: optBool(record, "enabled") ?? false,
      healthy: numOrZero(health, "healthy"),
      broken: numOrZero(health, "broken"),
      lastRun: strOrEmpty(record, "last_run"),
      lastError: strOrEmpty(record, "last_error"),
    }
  );
};

const parseOverview = (stats: Record<string, unknown>): Overview => {
  const queue = optRecord(stats, "queue");
  return {
    system: parseSystem(recordOrEmpty(stats, "system")),
    storage: parseStorage(optRecord(stats, "storage")),
    queuePending: queue && numOrZero(queue, "pending"),
    repair: parseRepair(optRecord(stats, "repair")),
  };
};

const systemTexts = (sys: SystemStats): Entry[] => [
  ["uptime", formatUptime(sys.uptimeSeconds)],
  ["start-time", `Started: ${orElse(sys.startTime, "-")}`],
  ["memory-label", sys.processRSS === "" ? "Go Runtime Memory" : "Process Memory (RSS)"],
  ["memory-used", orElse(orElse(sys.processRSS, sys.memoryUsed), "-")],
  ["heap-alloc", `Heap: ${orElse(sys.heapAlloc, "-")} · Released: ${orElse(sys.heapReleased, "-")}`],
  ["runtime-memory", `Go runtime: ${orElse(sys.memoryUsed, "-")}`],
  ["goroutines", formatNumber(sys.goroutines)],
  ["gc-cycles", `GC: ${formatNumber(sys.gcCycles)} cycles`],
  ["num-cpu", sys.numCPU ? String(sys.numCPU) : "-"],
  ["arch", orElse(sys.arch, "-")],
  ["os", orElse(sys.os, "-")],
  ["go-version", orElse(sys.goVersion, "-")],
];

const lastRunText = (repair: RepairStats): string => {
  if (repair.lastRun === "") {
    return "No check since the last restart";
  }
  const when = new Date(repair.lastRun).toLocaleString();
  return repair.lastError === "" ? `Last check: ${when}` : `Last check failed: ${when}`;
};

const libraryTexts = (overview: Overview): Entry[] => [
  ...(overview.storage
    ? ([
        ["db-size", formatBytes(overview.storage.dbSize)],
        ["total-entries", formatNumber(overview.storage.totalEntries)],
      ] satisfies Entry[])
    : []),
  ...(overview.queuePending === undefined
    ? []
    : ([["queue-pending", formatNumber(overview.queuePending)]] satisfies Entry[])),
  ...(overview.repair
    ? ([
        ["repair-healthy", formatNumber(overview.repair.healthy)],
        ["repair-broken", formatNumber(overview.repair.broken)],
        ["repair-state", overview.repair.enabled ? "Scheduled" : "Manual"],
        ["repair-last-run", lastRunText(overview.repair)],
      ] satisfies Entry[])
    : []),
];

const overviewTexts = (overview: Overview): Map<OverviewId, string> =>
  new Map([...systemTexts(overview.system), ...libraryTexts(overview)]);

const findOverview = (doc: Document): ReadonlyMap<string, HTMLElement> =>
  new Map(OVERVIEW_IDS.map((id) => [id, byId(id, HTMLElement, doc)]));

const renderOverview = (fields: ReadonlyMap<string, HTMLElement>, overview: Overview): void => {
  for (const [id, value] of overviewTexts(overview)) {
    const element = fields.get(id);
    if (element) {
      element.textContent = value;
    }
  }
};

export { findOverview, overviewTexts, parseOverview, renderOverview };

import { asArray, asRecord, num, numOrZero, optBool, optList, optNum, strOrEmpty } from "#ui/lib/common/json";
import type { ActiveRun, BrokenFile, EntryHealth, RepairRun, RepairStatus, RunStats } from "#ui/lib/repair/types";

type JSONRecord = Record<string, unknown>;

const listOrEmpty = (value: unknown, path: string): readonly unknown[] => (value === null ? [] : asArray(value, path));

const recordOrEmpty = (value: unknown, path: string): JSONRecord =>
  value === null || value === undefined ? {} : asRecord(value, path);

const parseStats = (value: unknown): RunStats => {
  const stats = recordOrEmpty(value, "stats");
  return {
    checked: numOrZero(stats, "checked"),
    broken: numOrZero(stats, "broken"),
    missing: numOrZero(stats, "missing"),
    unknown: numOrZero(stats, "unknown"),
    recovered: numOrZero(stats, "recovered"),
    switched: numOrZero(stats, "switched"),
  };
};

const parseActiveRun = (value: unknown): ActiveRun | undefined => {
  if (value === null || value === undefined) {
    return undefined;
  }
  const run = asRecord(value, "active_run");
  return {
    id: strOrEmpty(run, "id"),
    stage: strOrEmpty(run, "stage"),
    startedAt: strOrEmpty(run, "started_at"),
  };
};

const parseCounts = (value: unknown): Record<string, number> => {
  const counts = recordOrEmpty(value, "health_counts");
  return Object.fromEntries(Object.keys(counts).map((key) => [key, num(counts, key)]));
};

const parseRepairStatus = (value: unknown): RepairStatus => {
  const status = recordOrEmpty(value, "repair status");
  return {
    enabled: optBool(status, "enabled") ?? false,
    interval: strOrEmpty(status, "interval"),
    activeRun: parseActiveRun(status["active_run"]),
    healthCounts: parseCounts(status["health_counts"]),
  };
};

const parseRun = (value: unknown): RepairRun => {
  const run = asRecord(value, "run");
  return {
    trigger: strOrEmpty(run, "trigger"),
    status: strOrEmpty(run, "status"),
    startedAt: strOrEmpty(run, "started_at"),
    completedAt: strOrEmpty(run, "completed_at"),
    stats: parseStats(run["stats"]),
    tripped: optList(run, "tripped").map(String),
    error: strOrEmpty(run, "error"),
  };
};

const parseRuns = (value: unknown): RepairRun[] => listOrEmpty(value, "runs").map((item) => parseRun(item));

const parseBrokenFile = (value: unknown): BrokenFile => {
  const file = asRecord(value, "broken file");
  return {
    fileName: strOrEmpty(file, "file_name"),
    reason: strOrEmpty(file, "reason"),
    size: numOrZero(file, "size"),
    arr: strOrEmpty(file, "arr"),
    delivery: strOrEmpty(file, "delivery"),
    lastError: strOrEmpty(file, "last_error"),
  };
};

const parseEntry = (value: unknown): EntryHealth => {
  const entry = asRecord(value, "entry");
  const brokenFiles = optList(entry, "broken_files").map((item) => parseBrokenFile(item));
  return {
    entryName: strOrEmpty(entry, "entry_name"),
    itemId: strOrEmpty(entry, "item_id"),
    protocol: strOrEmpty(entry, "protocol"),
    provider: strOrEmpty(entry, "provider"),
    status: strOrEmpty(entry, "status"),
    fileCount: numOrZero(entry, "file_count"),
    brokenCount: optNum(entry, "broken_count") ?? brokenFiles.length,
    failureReason: strOrEmpty(entry, "failure_reason"),
    updatedAt: strOrEmpty(entry, "updated_at"),
    brokenFiles,
  };
};

const parseEntries = (value: unknown): EntryHealth[] => listOrEmpty(value, "entries").map((item) => parseEntry(item));

const runRequest = (protocol: string): RequestInit => ({ method: "POST", body: JSON.stringify({ protocol }) });

const parseLoosely = (body: string): unknown => {
  try {
    return JSON.parse(body);
  } catch {
    return undefined;
  }
};

const failureMessage = (body: string, status: number): string => {
  const data = parseLoosely(body);
  const reason: unknown =
    typeof data === "object" && data !== null && "error" in data && data.error !== "" ? data.error : body;
  return typeof reason === "string" && reason !== "" ? reason : `HTTP ${status}`;
};

export { failureMessage, parseEntries, parseEntry, parseRepairStatus, parseRuns, runRequest };

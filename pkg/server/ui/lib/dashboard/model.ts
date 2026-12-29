import { asRecord, num, optBool, optList, optNum, optStr, str } from "#ui/lib/common/json";
import type { ArrFail, Badge, DashboardState, ProtocolBadge, Torrent, TorrentPage } from "#ui/lib/dashboard/types";

const PER_PAGE = 20;
const PERCENT = 100;
const LOW_PERCENT = 25;
const MID_PERCENT = 75;

const STATE_BADGES: Readonly<Record<string, string>> = {
  queued: "badge-neutral",
  throttled: "badge-neutral",
  submitting: "badge-neutral",
  provider: "badge-info",
  awaiting_links: "badge-info",
  acting: "badge-info",
  complete: "badge-success",
  failed: "badge-error",
  deleting: "badge-warning",
};

const PROTOCOL_BADGES: Readonly<Record<string, ProtocolBadge>> = {
  torrent: { className: "badge-accent", icon: "bi-magnet", text: "Torrent" },
  nzb: { className: "badge-secondary", icon: "bi-newspaper", text: "Usenet" },
};

const parseArrFail = (value: unknown): ArrFail => {
  const record = asRecord(value, "arr_fail");
  const lastError = optStr(record, "last_error");
  const nextRetry = optStr(record, "next_retry");
  return {
    state: str(record, "state"),
    arr: str(record, "arr"),
    attempts: optNum(record, "attempts") ?? 0,
    ...(lastError === undefined ? {} : { lastError }),
    ...(nextRetry === undefined ? {} : { nextRetry }),
  };
};

const parseTorrent = (value: unknown): Torrent => {
  const record = asRecord(value, "torrent");
  const stalledSince = optStr(record, "stalled_since");
  const failureReason = optStr(record, "failure_reason");
  const arrFail =
    record["arr_fail"] === undefined || record["arr_fail"] === null ? undefined : parseArrFail(record["arr_fail"]);
  return {
    id: str(record, "id"),
    infoHash: str(record, "info_hash"),
    name: str(record, "name"),
    size: optNum(record, "size") ?? 0,
    progress: num(record, "progress"),
    category: optStr(record, "category") ?? "",
    protocol: optStr(record, "protocol") ?? "",
    activeProvider: optStr(record, "active_provider") ?? "",
    phase: optStr(record, "phase") ?? "",
    label: optStr(record, "label") ?? "",
    bad: optBool(record, "bad") ?? false,
    ...(stalledSince === undefined ? {} : { stalledSince }),
    ...(failureReason === undefined ? {} : { failureReason }),
    ...(arrFail === undefined ? {} : { arrFail }),
  };
};

const parseCategory = (value: unknown): string => {
  if (typeof value !== "string") {
    throw new TypeError("categories: expected strings");
  }
  return value;
};

const parseTorrentPage = (value: unknown): TorrentPage => {
  const record = asRecord(value, "torrents response");
  return {
    torrents: optList(record, "torrents").map((item) => parseTorrent(item)),
    total: optNum(record, "total") ?? 0,
    totalPages: optNum(record, "total_pages") ?? 0,
    categories: optList(record, "categories").map((item) => parseCategory(item)),
  };
};

const createDashboardState = (): DashboardState => ({
  torrents: [],
  total: 0,
  totalPages: 0,
  categories: [],
  page: 1,
  perPage: PER_PAGE,
  search: "",
  category: "",
  stateFilter: "",
  sortBy: "added_on",
  sortOrder: "desc",
  selected: new Set(),
});

const parseSort = (value: string): Pick<DashboardState, "sortBy" | "sortOrder"> => {
  if (value.endsWith("_asc")) {
    return { sortBy: value.replace("_asc", ""), sortOrder: "asc" };
  }
  return { sortBy: value.replace(/_desc$/u, ""), sortOrder: "desc" };
};

const torrentsURL = (state: DashboardState): string => {
  const params = new URLSearchParams({
    page: String(state.page),
    limit: String(state.perPage),
    sort_by: state.sortBy,
    sort_order: state.sortOrder,
  });
  for (const [key, value] of [
    ["search", state.search],
    ["category", state.category],
    ["state", state.stateFilter],
  ] as const) {
    if (value !== "") {
      params.set(key, value);
    }
  }
  return `/api/torrents?${params.toString()}`;
};

const deleteTorrentURL = (id: string, removeFromLibrary: boolean): string =>
  `/api/torrents/${encodeURIComponent(id)}?removeFromLibrary=${String(removeFromLibrary)}`;

const deleteSelectedURL = (ids: readonly string[], removeFromLibrary: boolean): string =>
  `/api/torrents?ids=${ids.map((id) => encodeURIComponent(id)).join(",")}&removeFromLibrary=${String(removeFromLibrary)}`;

const progressPercent = (progress: number): number => Math.round(progress * PERCENT);

const progressColor = (percent: number): string => {
  if (percent === PERCENT) {
    return "progress-success";
  }
  if (percent < LOW_PERCENT) {
    return "progress-error";
  }
  return percent < MID_PERCENT ? "progress-warning" : "progress-info";
};

const note = (parts: readonly string[]): string => (parts.length === 0 ? "" : ` (${parts.join("; ")})`);

const arrFailText = (arrFail: ArrFail | undefined): string => {
  if (arrFail === undefined) {
    return "";
  }
  const { arr, state, attempts, lastError, nextRetry } = arrFail;
  const reason = lastError === undefined ? [] : [lastError];
  switch (state) {
    case "pending":
    case "running": {
      const retry = nextRetry === undefined ? [] : [`retry ${new Date(nextRetry).toLocaleTimeString()}`];
      return `telling ${arr}${note(attempts === 0 ? [] : [...reason, ...retry])}`;
    }
    case "done": {
      return `told ${arr}`;
    }
    case "dead": {
      return `could not tell ${arr}${note(reason)}`;
    }
    default: {
      return `did not tell ${arr}`;
    }
  }
};

const stalledText = (stalledSince: string | undefined): string =>
  stalledSince === undefined ? "" : `no progress since ${new Date(stalledSince).toLocaleString()}`;

const stateBadge = (phase: string, label: string): Badge => ({
  className: STATE_BADGES[phase] ?? "badge-ghost",
  text: label === "" ? phase : label,
});

const protocolBadge = (protocol: string): ProtocolBadge =>
  PROTOCOL_BADGES[protocol] ?? {
    className: "badge-ghost",
    icon: "bi-question-circle",
    text: protocol === "" ? "Unknown" : protocol,
  };

export {
  arrFailText,
  createDashboardState,
  deleteSelectedURL,
  deleteTorrentURL,
  parseSort,
  parseTorrentPage,
  progressColor,
  progressPercent,
  protocolBadge,
  stalledText,
  stateBadge,
  torrentsURL,
};

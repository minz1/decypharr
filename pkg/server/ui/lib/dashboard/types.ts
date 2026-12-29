interface Torrent {
  id: string;
  infoHash: string;
  name: string;
  size: number;
  progress: number;
  category: string;
  protocol: string;
  activeProvider: string;
  phase: string;
  label: string;
  bad: boolean;
  stalledSince?: string;
  failureReason?: string;
  arrFail?: ArrFail;
}

interface ArrFail {
  state: string;
  arr: string;
  attempts: number;
  lastError?: string;
  nextRetry?: string;
}

interface TorrentPage {
  torrents: Torrent[];
  total: number;
  totalPages: number;
  categories: string[];
}

interface DashboardState extends TorrentPage {
  page: number;
  perPage: number;
  search: string;
  category: string;
  stateFilter: string;
  sortBy: string;
  sortOrder: "asc" | "desc";
  selected: Set<string>;
}

interface Badge {
  className: string;
  text: string;
}

interface ProtocolBadge extends Badge {
  icon: string;
}

interface DashboardRefs {
  torrentsList: HTMLElement;
  categoryFilter: HTMLSelectElement;
  selectAll: HTMLInputElement;
  batchDeleteBtn: HTMLButtonElement;
  batchDeleteLibraryBtn: HTMLButtonElement;
  refreshBtn: HTMLButtonElement;
  contextMenu: HTMLElement;
  paginationControls: HTMLElement;
  paginationInfo: HTMLElement;
  emptyState: HTMLElement;
}

interface MenuTorrent {
  id: string;
  hash: string;
  name: string;
}

interface Dashboard {
  refs: DashboardRefs;
  state: DashboardState;
  menuTorrent: MenuTorrent | undefined;
}

export type {
  ArrFail,
  Badge,
  Dashboard,
  DashboardRefs,
  DashboardState,
  MenuTorrent,
  ProtocolBadge,
  Torrent,
  TorrentPage,
};

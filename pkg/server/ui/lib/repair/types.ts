interface RunStats {
  checked: number;
  broken: number;
  missing: number;
  unknown: number;
  recovered: number;
  switched: number;
}

interface ActiveRun {
  id: string;
  stage: string;
  startedAt: string;
}

interface RepairStatus {
  enabled: boolean;
  interval: string;
  activeRun: ActiveRun | undefined;
  healthCounts: Readonly<Record<string, number>>;
}

interface RepairRun {
  trigger: string;
  status: string;
  startedAt: string;
  completedAt: string;
  stats: RunStats;
  tripped: string[];
  error: string;
}

interface BrokenFile {
  fileName: string;
  reason: string;
  size: number;
  arr: string;
  delivery: string;
  lastError: string;
}

interface EntryHealth {
  entryName: string;
  itemId: string;
  protocol: string;
  provider: string;
  status: string;
  fileCount: number;
  brokenCount: number;
  failureReason: string;
  updatedAt: string;
  brokenFiles: BrokenFile[];
}

interface PageButton {
  label: string;
  target: number | undefined;
  active: boolean;
  disabled: boolean;
}

interface StatusView {
  line: HTMLElement;
  runNow: HTMLButtonElement;
  stop: HTMLButtonElement;
  viewBroken: HTMLButtonElement;
  brokenBadge: HTMLElement;
  brokenModalCount: HTMLElement;
  panel: HTMLElement;
  stage: HTMLElement;
  runId: HTMLElement;
  started: HTMLElement;
  grid: HTMLElement;
}

interface HistoryView {
  body: HTMLElement;
  empty: HTMLElement;
}

interface BrokenView {
  modal: HTMLDialogElement;
  body: HTMLElement;
  empty: HTMLElement;
  bar: HTMLElement;
  info: HTMLElement;
  controls: HTMLElement;
}

interface RunModalView {
  modal: HTMLDialogElement;
  protocolAll: HTMLInputElement;
  protocols: HTMLInputElement[];
  submit: HTMLButtonElement;
}

interface RepairState {
  wasRunning: boolean;
  timer: ReturnType<typeof setTimeout> | undefined;
  broken: EntryHealth[];
  brokenPage: number;
}

interface RepairPage {
  status: StatusView;
  history: HistoryView;
  broken: BrokenView;
  run: RunModalView;
  state: RepairState;
}

export type {
  ActiveRun,
  BrokenFile,
  BrokenView,
  EntryHealth,
  HistoryView,
  PageButton,
  RepairPage,
  RepairRun,
  RepairState,
  RepairStatus,
  RunModalView,
  RunStats,
  StatusView,
};

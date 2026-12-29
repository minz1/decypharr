interface DownloadOptions {
  category: string;
  action: string;
  uncached: string;
  rmTrackerUrls: boolean;
}

const KEYS = {
  category: "downloadCategory",
  action: "downloadAction",
  uncached: "downloadUncached",
  rmTrackerUrls: "rmTrackerUrls",
} as const;

const loadDownloadOptions = (storage: Storage): DownloadOptions => ({
  category: storage.getItem(KEYS.category) ?? "",
  action: storage.getItem(KEYS.action) ?? "",
  uncached: storage.getItem(KEYS.uncached) ?? "",
  rmTrackerUrls: storage.getItem(KEYS.rmTrackerUrls) === "true",
});

const saveDownloadOptions = (storage: Storage, options: DownloadOptions): void => {
  storage.setItem(KEYS.category, options.category);
  storage.setItem(KEYS.action, options.action);
  storage.setItem(KEYS.uncached, options.uncached);
  storage.setItem(KEYS.rmTrackerUrls, String(options.rmTrackerUrls));
};

export type { DownloadOptions };
export { loadDownloadOptions, saveDownloadOptions };

import { describe, expect, it } from "vitest";

import { loadDownloadOptions, saveDownloadOptions } from "#ui/lib/download/options";

const stored = (entries: Readonly<Record<string, string>>): Storage => {
  localStorage.clear();
  for (const [key, value] of Object.entries(entries)) {
    localStorage.setItem(key, value);
  }
  return localStorage;
};

const options = { category: "sonarr", action: "download", uncached: "true", rmTrackerUrls: true };

const saved = {
  downloadCategory: "sonarr",
  downloadAction: "download",
  downloadUncached: "true",
  rmTrackerUrls: "true",
};

describe("the saved download options", () => {
  it("leave everything to the profile when nothing is saved", () => {
    expect(loadDownloadOptions(stored({}))).toStrictEqual({
      category: "",
      action: "",
      uncached: "",
      rmTrackerUrls: false,
    });
  });

  it("are read from their keys", () => {
    expect(loadDownloadOptions(stored(saved))).toStrictEqual(options);
  });

  it("are written under the same keys", () => {
    const storage = stored({});
    saveDownloadOptions(storage, options);

    expect(Object.fromEntries(Object.keys(saved).map((key) => [key, storage.getItem(key)]))).toStrictEqual(saved);
  });
});

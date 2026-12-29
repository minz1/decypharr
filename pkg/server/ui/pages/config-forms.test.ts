import { describe, expect, it, vi } from "vitest";

import { JSON_NULL } from "#ui/lib/common/json";
import {
  bootSettings,
  click,
  fill,
  isHidden,
  member,
  posts,
  respond,
  savedBody,
  settingsLoaded,
  submitSettings,
  waitForToast,
} from "#ui/lib/testing/config";
import { element } from "#ui/lib/testing/dom";

type Page = Awaited<ReturnType<typeof bootSettings>>;

const texts = (selector: string): string[] =>
  [...document.querySelectorAll(selector)].map((node) => node.textContent.replaceAll(/\s+/gu, " ").trim());

const values = (selector: string): string[] =>
  [...document.querySelectorAll<HTMLInputElement | HTMLSelectElement>(selector)].map((control) => control.value);

const conditionRows = (): string[][] =>
  [...document.querySelectorAll<HTMLElement>("[data-vf-condition]")].map((row) => [
    row.dataset["vfCondition"] ?? "",
    row.dataset["vfCurrentField"] ?? "",
  ]);

const exists = (selector: string): boolean => document.querySelector(selector) !== null;

const status = (): string => element("#virtualFolderEditorStatus", HTMLElement).textContent;

const loaded = async (options?: Parameters<typeof bootSettings>[0]): Promise<Page> => {
  const page = await bootSettings(options);
  await settingsLoaded();
  return page;
};

const fillFields = (prefix: string, fields: Readonly<Record<string, string>>): void => {
  for (const [name, value] of Object.entries(fields)) {
    fill(`[name="${prefix}.${name}"]`, value);
  }
};

const addProfileAndProvider = (): void => {
  click("#addProfileBtn");
  click('.profile-config[data-index="0"] [data-action="remove-profile"]');
  click("#addProfileBtn");
  fillFields("profile[1]", { name: "manual" });
  fillFields("profile[2]", { name: "radarr", category: "movies", download_action: "strm" });
  fillFields("profile[2].arr", { type: "radarr", host: "http://radarr:7878", api_key_env: "RADARR_API_KEY" });
  click('[name="profile[2].arr.import_webhook"]');
  click("#addUsenetProviderBtn");
  fillFields("usenet.providers[0]", { host: "news.example", username: "u", password: "p" });
};

const sentProvider = {
  host: "news.example",
  port: 119,
  username: "u",
  password: "p",
  backbone: "",
  ssl: false,
  max_connections: 100,
  priority: 1,
  backup: false,
  tls_server_name: "",
};

const sentProfiles = [
  { name: "manual", category: "manual", download_action: "symlink", download_uncached: false, arr: JSON_NULL },
  {
    name: "radarr",
    category: "movies",
    download_action: "strm",
    download_uncached: false,
    arr: {
      type: "radarr",
      host: "http://radarr:7878",
      api_key_env: "RADARR_API_KEY",
      api_key: "",
      auto_fail_bad_releases: false,
      import_webhook: true,
    },
  },
];

describe("debrid cards", () => {
  it("adds a debrid above the stored one and removes the stored one", async () => {
    await loaded();
    click("#addDebridBtn");
    const added = {
      titles: texts(".debrid-config [data-card-title]"),
      labelFor: element('.debrid-config[data-index="1"] label', HTMLLabelElement).htmlFor,
    };
    click('.debrid-config[data-index="0"] [data-action="remove-debrid"]');

    expect({ added, left: texts(".debrid-config [data-card-title]") }).toStrictEqual({
      added: { titles: ["Debrid #2", "Debrid #1"], labelFor: "debrid[1].name" },
      left: ["Debrid #2"],
    });
  });
});

describe("client profile and usenet cards", () => {
  it("adds and removes profiles and usenet providers, numbering past removed cards", async () => {
    const { requests } = await loaded();
    addProfileAndProvider();
    submitSettings();
    const body = await savedBody(requests);

    expect({
      profiles: texts(".profile-config [data-card-title]"),
      provider: texts('label[for="usenet_provider_0_host"]'),
      sentProfiles: body["profiles"],
      sentProviders: member(body["usenet"], "providers"),
    }).toStrictEqual({
      profiles: ["Client Profile #3", "Client Profile #2"],
      provider: ["Server Host"],
      sentProfiles,
      sentProviders: [sentProvider],
    });
  });

  it("shows the arr fields only while an arr is chosen", async () => {
    await loaded();
    const fields = '.profile-config[data-index="0"] [data-arr-fields]';
    const before = isHidden(fields);
    fill('[name="profile[0].arr.type"]', "");
    const without = isHidden(fields);
    fill('[name="profile[0].arr.type"]', "radarr");

    expect({ before, without, after: isHidden(fields) }).toStrictEqual({ before: false, without: true, after: false });
  });
});

describe("adding virtual folders", () => {
  it("adds a folder with one blank condition and names it as it is typed", async () => {
    await loaded();
    click("#addVirtualFolderBtn");
    const before = [element("[data-vf-title]", HTMLElement).textContent, status(), exists("[data-vf-empty-state]")];
    fill("[data-vf-name]", "4K Movies");

    expect({ before, after: element("[data-vf-title]", HTMLElement).textContent, rows: conditionRows() }).toStrictEqual(
      {
        before: ["New virtual folder 1", "Added New virtual folder 1.", false],
        after: "4K Movies",
        rows: [["0", "entry_name"]],
      },
    );
  });

  it("fills the blank condition with a sample, then adds one after it", async () => {
    await loaded();
    click("#addVirtualFolderBtn");
    click('[data-action="apply-sample"][data-sample="4k"]');
    click('[data-action="apply-sample"][data-sample="torrent"]');

    expect({ rows: conditionRows(), values: values("[data-vf-value]"), status: status() }).toStrictEqual({
      rows: [
        ["0", "entry_name"],
        ["1", "protocol"],
      ],
      values: ["2160p", "torrent"],
      status: "Torrent only example applied. You can edit it before saving.",
    });
  });
});

describe("editing virtual folder conditions", () => {
  it("rebuilds a condition when its field changes and removes it", async () => {
    await loaded();
    click("#addVirtualFolderBtn");
    fill("[data-vf-value]", "keep me");
    fill("[data-vf-field]", "file_count");
    const changed = [
      element("[data-vf-value]", HTMLInputElement).type,
      values("[data-vf-value]"),
      values("[data-vf-operator]"),
    ];
    click('[data-action="remove-condition"]');

    expect({ changed, rows: conditionRows(), none: exists("[data-vf-no-conditions]") }).toStrictEqual({
      changed: ["number", [""], ["greater_than"]],
      rows: [],
      none: true,
    });
  });

  it("removes a folder only after the confirmation", async () => {
    const { confirms } = await loaded({ answers: [false, true] });
    click("#addVirtualFolderBtn");
    click('[data-action="remove-folder"]');
    await vi.waitFor(() => {
      expect(confirms).toHaveLength(1);
    });
    const kept = exists("[data-virtual-folder]");
    click('[data-action="remove-folder"]');
    await vi.waitFor(() => {
      expect(document.querySelector("[data-vf-empty-state]")).not.toBeNull();
    });

    expect({ kept, confirms: confirms.length, empty: exists("[data-vf-empty-state]"), status: status() }).toStrictEqual(
      {
        kept: true,
        confirms: 2,
        empty: true,
        status: "this virtual folder removed. Save settings to apply this change.",
      },
    );
  });
});

describe("previewing a virtual folder", () => {
  const preview = { total: 1, samples: [{ name: "<b>x</b>", provider: "rd", size: 1024 }] };

  it("shows a folder's errors before asking the server", async () => {
    const { requests } = await loaded();
    click("#addVirtualFolderBtn");
    click('[data-action="preview"]');

    expect({ errors: texts("[data-vf-preview-result] li"), sent: posts(requests, "preview") }).toStrictEqual({
      errors: ["Folder name is required.", "Condition 1 needs a value."],
      sent: [],
    });
  });

  it("previews matches as text", async () => {
    const { requests } = await loaded({ routes: { "POST api/virtual-folders/preview": () => respond(200, preview) } });
    click("#addVirtualFolderBtn");
    fill("[data-vf-name]", "Movies 4K");
    fill("[data-vf-value]", "2160p");
    click('[data-action="preview"]');
    await vi.waitFor(() => {
      expect(texts("[data-vf-preview-result] li")).toStrictEqual(["<b>x</b>rd · 1 KB"]);
    });

    expect(posts(requests, "preview").map((request) => request.body)).toStrictEqual([
      '{"folder":{"name":"Movies 4K","match":"all","include_bad":false,"conditions":[{"field":"entry_name","operator":"contains","value":"2160p","case_sensitive":false}]},"limit":5}',
    ]);
  });
});

describe("saving virtual folders", () => {
  it("blocks a save on an invalid folder and lists why", async () => {
    const { requests } = await loaded();
    click("#addVirtualFolderBtn");
    click('[data-tab="profiles"]');
    submitSettings();
    await waitForToast(
      "alert-error Error saving configuration: Virtual folder #1: Folder name is required.Virtual folder #1: Condition 1 needs a value.",
    );

    expect({
      posts: posts(requests, "api/config"),
      listed: texts("[data-vf-validation-list] li"),
      shown: isHidden('[data-subtab-panel="virtual-folders"]'),
    }).toStrictEqual({
      posts: [],
      listed: ["Virtual folder #1: Folder name is required.", "Virtual folder #1: Condition 1 needs a value."],
      shown: false,
    });
  });
});

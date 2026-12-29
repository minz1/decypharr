import { describe, expect, it, vi } from "vitest";

import {
  bootSettings,
  click,
  fill,
  member,
  respond,
  savedBody,
  settingsLoaded,
  submitSettings,
} from "#ui/lib/testing/config";
import { element } from "#ui/lib/testing/dom";

const provider = (host: string, priority: number): Record<string, unknown> => ({
  host,
  username: "u",
  password: "p",
  priority,
});

const priority = (index: number): string => `[name="usenet.providers[${index}].priority"]`;

const addedPriority = (index: number): string => {
  click("#addUsenetProviderBtn");
  return element(priority(index), HTMLInputElement).value;
};

const loadedWithBlankPriorities = async (): Promise<void> => {
  const config = { usenet: { providers: [provider("a", 5), provider("b", 0), provider("c", 0)] } };
  await bootSettings({ routes: { "GET api/config": () => respond(200, config) } });
  await vi.waitFor(() => {
    expect(element('[name="usenet.providers[2].host"]', HTMLInputElement).value).toBe("c");
  });
  fill(priority(1), "");
  fill(priority(2), "");
};

describe("new usenet providers", () => {
  it("rank after the priorities blank fields resolve to at save", async () => {
    await loadedWithBlankPriorities();
    const first = addedPriority(3);
    fill(priority(0), "1");
    fill(priority(3), "");

    expect([first, addedPriority(4)]).toStrictEqual(["6", "5"]);
  });
});

describe("a saved usenet password", () => {
  it("is sent back as the placeholder when its field is blanked", async () => {
    const config = {
      debrids: [{ provider: "realdebrid", name: "rd", api_key: "********" }],
      usenet: { providers: [{ host: "a", username: "u", password: "********" }] },
      mount: { type: "none" },
    };
    const { requests } = await bootSettings({ routes: { "GET api/config": () => respond(200, config) } });
    await settingsLoaded();
    fill('[name="usenet.providers[0].password"]', "");
    submitSettings();
    const body = await savedBody(requests);

    expect(member(body["usenet"], "providers")).toMatchObject([{ host: "a", password: "********" }]);
  });
});

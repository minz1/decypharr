import { describe, expect, it, vi } from "vitest";

import { bootSettings, click, fill, respond } from "#ui/lib/testing/config";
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

import { byId } from "#ui/lib/common/dom";
import { JSON_NULL, asArray, asRecord } from "#ui/lib/common/json";
import { appendCard, cardIndex, nextIndex, sortedCards } from "#ui/lib/config/cards";
import { assign, checkedOf, named, orDefault } from "#ui/lib/config/form";

const DEFAULT_ACTION = "symlink";

const profileContainer = (doc: Document): HTMLElement => byId("profileConfigs", HTMLElement, doc);

const showArrFields = (card: Element): void => {
  const type = card.querySelector<HTMLSelectElement>('[data-field="arr.type"]')?.value ?? "";
  card.querySelector("[data-arr-fields]")?.classList.toggle("hidden", type === "");
};

const fillProfile = (card: Element, index: number, data: Record<string, unknown>): void => {
  const { arr, ...profile } = data;
  const settings = arr === undefined || arr === null ? {} : asRecord(arr, "arr");
  for (const [key, value] of Object.entries(profile)) {
    assign(named(card, `profile[${index}].${key}`), value);
  }
  for (const [key, value] of Object.entries(settings)) {
    assign(named(card, `profile[${index}].arr.${key}`), value);
  }
  showArrFields(card);
};

const addProfile = (doc: Document, data: Record<string, unknown> = {}, prepend = false): void => {
  const container = profileContainer(doc);
  const index = nextIndex(container);
  const path = (field: string): string => `profile[${index}].${field}`;
  const card = appendCard(doc, container, {
    index,
    template: "config-profile",
    title: `Client Profile #${index + 1}`,
    names: { name: path, id: path },
    prepend,
  });
  fillProfile(card, index, data);
};

const populateProfiles = (doc: Document, value: unknown): void => {
  if (value === undefined || value === null) {
    return;
  }
  for (const profile of asArray(value, "profiles")) {
    addProfile(doc, asRecord(profile, "profile"));
  }
};

const profileFrom = (card: Element): Record<string, unknown> => {
  const field = (key: string): ReturnType<typeof named> => named(card, `profile[${cardIndex(card)}].${key}`);
  const text = (key: string): string => field(key)?.value.trim() ?? "";
  const checked = (key: string): boolean => checkedOf(field(key)) ?? false;
  return {
    name: text("name"),
    category: orDefault(text("category"), text("name")),
    download_action: orDefault(text("download_action"), DEFAULT_ACTION),
    download_uncached: checked("download_uncached"),
    arr:
      text("arr.type") === ""
        ? JSON_NULL
        : {
            type: text("arr.type"),
            host: text("arr.host"),
            api_key_env: text("arr.api_key_env"),
            api_key: text("arr.api_key"),
            auto_fail_bad_releases: checked("arr.auto_fail_bad_releases"),
            import_webhook: checked("arr.import_webhook"),
          },
  };
};

const collectProfiles = (doc: Document): Record<string, unknown>[] =>
  sortedCards(profileContainer(doc), ".profile-config").map((card) => profileFrom(card));

export { addProfile, collectProfiles, populateProfiles, showArrFields };

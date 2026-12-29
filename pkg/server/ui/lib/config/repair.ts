import { asRecord, optBool, optNum, optStr } from "#ui/lib/common/json";
import { checkedOf, intOr, numberText, setChecked, setText, withId } from "#ui/lib/config/form";

const DURATIONS = ["interval", "breaker_window"] as const;

const field = (doc: Document, key: string): ReturnType<typeof withId> => withId(doc, `repair.${key}`);

const populateRepair = (doc: Document, value: unknown): void => {
  const repair = value === undefined || value === null ? {} : asRecord(value, "repair");
  setChecked(field(doc, "enabled"), optBool(repair, "enabled") === true);
  for (const key of DURATIONS) {
    setText(field(doc, key), optStr(repair, key) ?? "");
  }
  setText(field(doc, "breaker_threshold"), numberText(optNum(repair, "breaker_threshold")));
};

const collectRepair = (doc: Document): Record<string, unknown> => ({
  enabled: checkedOf(field(doc, "enabled")) ?? false,
  ...Object.fromEntries(DURATIONS.map((key) => [key, field(doc, key)?.value.trim() ?? ""])),
  breaker_threshold: intOr(field(doc, "breaker_threshold")?.value, 0),
});

export { collectRepair, populateRepair };

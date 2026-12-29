import { describe, expect, inject, it } from "vitest";

import { assembleSettings, collectSections, populateSections } from "#ui/lib/config/sections";
import { loadFixture } from "#ui/lib/testing/fixture";
import { isExcluded, leavesOf, readExclusions, roundTripMismatches } from "#ui/lib/testing/round-trip";

describe("the settings sections", () => {
  it("round-trips every config field", () => {
    loadFixture("config");
    populateSections(document, inject("configSample"));
    const collected = assembleSettings(collectSections(document));

    expect(roundTripMismatches(inject("configSample"), collected, inject("configExclusions"))).toStrictEqual([]);
  });
});

const onlyTrue = (value: unknown, path: string, flag: string): unknown => {
  if (typeof value === "boolean") {
    return path === flag;
  }
  if (Array.isArray(value)) {
    return value.map((item) => onlyTrue(item, `${path}[]`, flag));
  }
  if (typeof value === "object" && value !== null) {
    return Object.fromEntries(
      Object.entries(value).map(([key, item]) => [key, onlyTrue(item, path === "" ? key : `${path}.${key}`, flag)]),
    );
  }
  return value;
};

const exclusions = readExclusions(inject("configExclusions"));
const flags = [...leavesOf(inject("configSample"))]
  .filter(([path, values]) => !isExcluded(exclusions, path) && values.some((value) => typeof value === "boolean"))
  .map(([path]) => path);
const trueFlags = (body: unknown): string[] =>
  [...leavesOf(body)]
    .filter(([path, values]) => !isExcluded(exclusions, path) && values.includes(true))
    .map(([path]) => path);

describe("each settings checkbox", () => {
  it("covers the sample's flags", () => {
    expect(flags.length).toBeGreaterThan(0);
  });

  it.each(flags)("%s alone saves as the only true flag", (flag) => {
    loadFixture("config");
    populateSections(document, onlyTrue(inject("configSample"), "", flag));
    const body = assembleSettings(collectSections(document));

    expect(trueFlags(body)).toStrictEqual([flag]);
  });
});

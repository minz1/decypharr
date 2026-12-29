import { describe, expect, it } from "vitest";

import { validateSettings } from "#ui/lib/config/validate";

const valid = {
  debrids: [{ name: "rd", api_key: "k", provider: "realdebrid" }],
  profiles: [
    { name: "sonarr", arr: { type: "sonarr", host: "http://sonarr:8989", api_key_env: "SONARR_API_KEY" } },
    { name: "manual" },
  ],
  virtual_folders: [],
  mount: { type: "dfs", mount_path: "/mnt" },
  smb: { enabled: false },
};

describe("validating settings before a save", () => {
  it("passes a valid form", () => {
    expect(validateSettings(valid)).toStrictEqual([]);
  });

  it("reports each problem", () => {
    expect(
      validateSettings({
        debrids: [
          { name: "", api_key: "k", provider: "realdebrid" },
          { name: "Movies", api_key: "k", provider: "x" },
        ],
        profiles: [
          { name: "", arr: { type: "sonarr", host: "not a url", api_key: "k" } },
          { name: "tv", arr: { type: "sonarr", host: "http://sonarr:8989", api_key: "" } },
        ],
        virtual_folders: [
          { name: "torrents", match: "all", conditions: [] },
          { name: "movies", match: "all", conditions: [] },
          { name: "Dup", match: "all", conditions: [] },
          { name: "dup", match: "all", conditions: [] },
        ],
        mount: { type: "dfs", mount_path: "" },
        smb: { enabled: true, username: "", password: "" },
      }),
    ).toStrictEqual([
      "Debrid service #1: Name, API key are required",
      "Client profile #1: Name is required",
      "Client profile #1: Invalid Arr host URL format",
      'Client profile "tv": the Arr needs a host URL and an API key',
      'Virtual folder "torrents": the name conflicts with a built-in or provider folder.',
      'Virtual folder "movies": the name conflicts with a built-in or provider folder.',
      'Virtual folder "dup" is defined more than once.',
      'Mounts: mount path is required unless the mount type is "No Mount"',
      "Shares > SMB: username and password are required when SMB is enabled",
    ]);
  });

  it("names a single missing SMB credential and allows no mount path for no mount", () => {
    expect(
      validateSettings({
        ...valid,
        mount: { type: "none", mount_path: "" },
        smb: { enabled: true, username: "u", password: "" },
      }),
    ).toStrictEqual(["Shares > SMB: password is required when SMB is enabled"]);
  });
});

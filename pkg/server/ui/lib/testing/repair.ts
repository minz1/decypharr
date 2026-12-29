import { expect, onTestFinished, vi } from "vitest";

import { stubAPI } from "#ui/lib/testing/api";
import { settle } from "#ui/lib/testing/dom";
import { loadFixture } from "#ui/lib/testing/fixture";

const IDLE_STATUS = { enabled: true, interval: "24h", health_counts: { broken: 1, healthy: 4 } };

type Routes = Parameters<typeof stubAPI>[0];

const REPAIR_ROUTES: Routes = {
  "GET /api/repair/status": () => Response.json(IDLE_STATUS),
  "GET /api/repair/runs": () => Response.json([]),
};

const LOAD_REQUESTS = Object.keys(REPAIR_ROUTES).length;

const bootRepair = async (routes: Routes = {}, fixture = "repair"): Promise<ReturnType<typeof stubAPI>> => {
  vi.resetModules();
  if (!vi.isFakeTimers()) {
    // Real poll timers would outlive the test and call the next test's fetch stub.
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    onTestFinished(() => {
      vi.useRealTimers();
    });
  }
  loadFixture(fixture);
  const requests = stubAPI({ ...REPAIR_ROUTES, ...routes });
  await import("#ui/pages/repair");
  await vi.waitFor(() => {
    expect(requests.length).toBeGreaterThanOrEqual(LOAD_REQUESTS);
  });
  await settle();
  return requests;
};

const brokenEntry = (name: string, updatedAt = ""): Record<string, unknown> => ({
  entry_name: name,
  item_id: `id/${name}`,
  protocol: "torrent",
  provider: "torbox",
  status: "broken",
  file_count: 3,
  broken_count: 1,
  failure_reason: "missing",
  updated_at: updatedAt,
  broken_files: [
    { file_name: `${name}.mkv`, reason: "404", size: 1536, arr: "sonarr", delivery: "pending", last_error: "refused" },
  ],
});

export { IDLE_STATUS, bootRepair, brokenEntry };

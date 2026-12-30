import { renderHook, waitFor } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { queryClientWrapper } from "@/test/render";
import { useLogsInsights, type LogsInsightsResponse } from "./logs-insights";

const state = vi.hoisted(() => ({ userId: 1, isAdmin: true, get: vi.fn() }));
vi.mock("@/lib/auth", () => ({
  useAuth: () => ({ user: { user_id: state.userId }, isAdmin: state.isAdmin }),
}));
vi.mock("./client", () => ({ api: { get: state.get } }));

function insights(total: number, failed: number, p95_ms: number, slowest_ms: number): LogsInsightsResponse {
  return {
    totals: { total, failed, p95_ms, slowest_ms, spark_total: [total], spark_failed: [failed], spark_p95: [p95_ms] },
    error_by_stage: [],
  };
}

beforeEach(() => { state.get.mockReset(); });

it.each([
  { from: { userId: 1, isAdmin: true }, to: { userId: 2, isAdmin: false } },
  { from: { userId: 2, isAdmin: false }, to: { userId: 3, isAdmin: false } },
  { from: { userId: 1, isAdmin: true }, to: { userId: 1, isAdmin: false } },
])("fetches separate statistics for $to rather than reusing the same range from $from", async ({ from, to }) => {
  Object.assign(state, from);
  const previous = insights(55, 7, 300, 400);
  const next = insights(3, 1, 20, 30);
  let resolveNext!: (response: LogsInsightsResponse) => void;
  state.get.mockResolvedValueOnce(previous).mockReturnValueOnce(new Promise<LogsInsightsResponse>((resolve) => {
    resolveNext = resolve;
  }));
  const wrapper = queryClientWrapper();
  const range = { start: 1000, end: 2000 };
  const first = renderHook(() => useLogsInsights(range), { wrapper });
  await waitFor(() => expect(first.result.current.data).toEqual(previous));
  first.unmount();

  Object.assign(state, to);
  const second = renderHook(() => useLogsInsights(range), { wrapper });
  expect(second.result.current.data).toBeUndefined();
  expect(second.result.current.isPending).toBe(true);
  expect(state.get.mock.calls).toEqual([
    ["/logs/insights?start=1000&end=2000"],
    ["/logs/insights?start=1000&end=2000"],
  ]);
  resolveNext(next);
  await waitFor(() => expect(second.result.current.data).toEqual(next));
});

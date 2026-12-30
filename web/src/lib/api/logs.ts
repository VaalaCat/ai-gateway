import { useQuery, type UseQueryOptions } from "@tanstack/react-query";
import { api, buildQuery } from "./client";
import { useAuth } from "@/lib/auth";
import type { PaginatedResponse, PaginatedParams, UsageLog, UsageLogTrace } from "@/lib/types";

interface UseLogsParams extends PaginatedParams {
  start?: number;
  end?: number;
  user_id?: number;
  funding_source_id?: number;
  plan_id?: number;
  token_id?: number;
  channel_id?: number;
  model_name?: string;
  status?: string;
  private_channel_id?: number;
  request_id?: string;
}

export function useLogs(
  params: UseLogsParams = {},
  options?: Omit<UseQueryOptions<PaginatedResponse<UsageLog>>, "queryKey" | "queryFn">,
  scope: "admin" | "portal" = "portal",
) {
  const { user } = useAuth();
  return useQuery({
    queryKey: ["logs", scope, user?.user_id, params],
    queryFn: ({ signal }) => api.get<PaginatedResponse<UsageLog>>(`${scope === "admin" ? "/admin" : ""}/logs${buildQuery(params)}`, { signal }),
    // 切窗回来不静默重取:自动刷新只走显式的 refetchInterval(spec §9.3)
    refetchOnWindowFocus: false,
    ...options,
  });
}

export function useLogTrace(requestId: string | null) {
  const { user, isAdmin } = useAuth();
  return useQuery({
    queryKey: ["log-trace", user?.user_id, isAdmin, requestId],
    queryFn: ({ signal }) => api.get<UsageLogTrace[]>(`/logs/${requestId}/trace`, { signal }),
    enabled: !!requestId,
  });
}

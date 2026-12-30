import { useMutation, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useAuth } from "@/lib/auth";
import type { PaginatedResponse } from "@/lib/types";
import type {
  BillingAccount,
  BillingPlan,
  BillingPlanInput,
  FundingSource,
  FundingSourceOption,
  PurchaseInput,
  QuotaOwnerType,
  QuotaRecord,
  QuotaSpec,
  QuotaUsage,
} from "@/lib/types/budget";
import { api, ApiError, buildQuery } from "./client";

const admin = "/admin/billing";
export const HISTORY_SIZE = 10;

async function getAll<T>(path: string, params: object, signal: AbortSignal): Promise<T[]> {
  const rows: T[] = [];
  for (let page = 1; ; page++) {
    const batch = await api.get<PaginatedResponse<T>>(`${path}${buildQuery({ ...params, page, page_size: 100 })}`, {
      signal,
    });
    rows.push(...(batch.data ?? []));
    if (rows.length >= batch.total || !batch.data?.length) return rows;
  }
}

export function useBillingAccount(page = 1, pageSize = HISTORY_SIZE) {
  const { user } = useAuth();
  return useQuery({
    queryKey: ["billing-account", user?.user_id, page, pageSize],
    enabled: !!user,
    queryFn: ({ signal }) =>
      api.get<BillingAccount>(`/billing/account?page=${page}&page_size=${pageSize}`, { signal }),
  });
}
export function usePurchasablePlans() {
  const { user } = useAuth();
  return useQuery({
    queryKey: ["billing-purchasable", user?.user_id],
    enabled: !!user,
    queryFn: ({ signal }) => getAll<BillingPlan>("/billing/plans", {}, signal),
  });
}

function invalidateAccount(client: QueryClient) {
  return Promise.all(
    [
      "billing-account",
      "billing-funding-source-options",
      "billing-purchasable",
      "profile",
      "users",
      "stats",
      "billing-overview",
      "billing-insights",
      "billing-token-list",
      "billing-channel-list",
    ].map((key) => client.invalidateQueries({ queryKey: [key] })),
  );
}
export function usePurchasePlan() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: ({ planId, ...input }: PurchaseInput) =>
      api.post<FundingSource>(`/billing/plans/${planId}/purchase`, input),
    onSuccess: () => invalidateAccount(client),
  });
}
export function useGrantPlan() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: ({ userId, ...input }: { userId: number; plan_id: number; operation_id: string }) =>
      api.post<FundingSource>(`/admin/users/${userId}/funding-sources`, input),
    onSuccess: async () => {
      await Promise.all([
        client.invalidateQueries({ queryKey: ["billing-admin", "sources"] }),
        invalidateAccount(client),
      ]);
    },
  });
}
export function useAdminPlans(enabled = true) {
  const { user, isAdmin } = useAuth();
  return useQuery({
    queryKey: ["billing-admin", "plans", user?.user_id],
    enabled: isAdmin && enabled,
    queryFn: ({ signal }) => getAll<BillingPlan>(`${admin}/plans`, {}, signal),
  });
}
export function useSavePlan() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: ({ id, ...input }: { id?: number } & BillingPlanInput) =>
      id ? api.put<BillingPlan>(`${admin}/plans/${id}`, input) : api.post<BillingPlan>(`${admin}/plans`, input),
    onSuccess: () => invalidatePlanLists(client),
  });
}
export function useSetPlanPurchasable() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: ({ id, purchasable }: { id: number; purchasable: boolean }) =>
      api.put<{ status: string }>(`${admin}/plans/${id}/purchasable`, { purchasable }),
    onSuccess: () => invalidatePlanLists(client),
  });
}
async function invalidatePlanLists(client: QueryClient) {
  await Promise.all([
    client.invalidateQueries({ queryKey: ["billing-admin", "plans"] }),
    client.invalidateQueries({ queryKey: ["billing-purchasable"] }),
  ]);
}
export function useFundingSources(userId: number) {
  const { user, isAdmin } = useAuth();
  return useQuery({
    queryKey: ["billing-admin", "sources", user?.user_id, userId],
    enabled: isAdmin && userId > 0,
    queryFn: ({ signal }) => getAll<FundingSource>(`${admin}/funding-sources`, { user_id: userId }, signal),
  });
}

export function useFundingSourceOptions(userId?: number, enabled = true) {
  const { user, isAdmin } = useAuth();
  const ownerId = isAdmin ? userId : user?.user_id;
  return useQuery({
    queryKey: ["billing-funding-source-options", isAdmin, user?.user_id, ownerId],
    enabled: enabled && !!user && !!ownerId,
    retry: false,
    queryFn: ({ signal }) => getAll<FundingSourceOption>(
      `${isAdmin ? admin : "/billing"}/funding-source-options`,
      isAdmin ? { user_id: ownerId } : {},
      signal,
    ),
  });
}
export function useUpdateFundingSource() {
  const client = useQueryClient();
  return useMutation({
    mutationFn: ({ id, ...input }: { id: number; expires_at?: number; priority?: number; end?: true }) =>
      input.end
        ? api.delete(`${admin}/funding-sources/${id}`)
        : api.put<FundingSource>(`${admin}/funding-sources/${id}`, input),
    onSuccess: async () => {
      await Promise.all([
        client.invalidateQueries({ queryKey: ["billing-admin", "sources"] }),
        client.invalidateQueries({ queryKey: ["billing-admin", "quotas"] }),
        invalidateAccount(client),
      ]);
    },
  });
}
export function useQuotas(ownerType: QuotaOwnerType, ownerId: number) {
  const { user, isAdmin } = useAuth();
  return useQuery({
    queryKey: ["billing-admin", "quotas", user?.user_id, ownerType, ownerId],
    enabled: isAdmin && ownerId > 0,
    queryFn: ({ signal }) =>
      getAll<QuotaRecord>(`${admin}/quotas`, { owner_type: ownerType, owner_id: ownerId }, signal),
  });
}
export function useQuotaUsage(quotaId: number, periodStart: number, enabled: boolean) {
  const { user, isAdmin } = useAuth();
  return useQuery({
    queryKey: ["billing-admin", "usage", user?.user_id, quotaId, periodStart],
    enabled: isAdmin && enabled,
    queryFn: ({ signal }) =>
      api.get<PaginatedResponse<QuotaUsage>>(`${admin}/quota-usages?quota_id=${quotaId}&period_start=${periodStart}`, {
        signal,
      }),
  });
}

type QuotaChange =
  | { kind: "create"; owner_type: QuotaOwnerType; owner_id: number; spec: QuotaSpec }
  | { kind: "edit"; id: number; spec: QuotaSpec }
  | { kind: "end"; id: number }
  | { kind: "usage"; id: number; period_start: number; used: number };
export function useQuotaChange(ownerType: QuotaOwnerType) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: async (change: QuotaChange) => {
      const path = `${admin}/quotas`;
      switch (change.kind) {
        case "create":
          return api.post<QuotaRecord>(path, {
            owner_type: change.owner_type,
            owner_id: change.owner_id,
            ...change.spec,
          });
        case "edit":
          return api.put<QuotaRecord>(`${path}/${change.id}`, change.spec);
        case "end":
          return api.delete(`${path}/${change.id}`);
        case "usage":
          return api.put(`${path}/${change.id}/usage`, { period_start: change.period_start, used: change.used });
      }
    },
    onSuccess: async () => {
      const keys = [["billing-admin", "quotas"], ["billing-admin", "usage"], ["billing-account"]];
      if (ownerType === "channel") keys.push(["channels"]);
      await Promise.all(keys.map((queryKey) => client.invalidateQueries({ queryKey })));
    },
  });
}
export function budgetErrorCode(error: unknown) {
  return error instanceof ApiError ? error.body?.code : undefined;
}

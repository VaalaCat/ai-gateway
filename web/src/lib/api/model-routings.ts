import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { api, buildQuery } from "./client";
import type {
  ModelRouting,
  RoutingMember,
  RoutingCandidates,
  RoutingNamesResp,
  RoutingPreview,
  PaginatedResponse,
  PaginatedParams,
} from "@/lib/types";

export const ROUTING_ERROR_KEYS: Record<string, string> = {
  duplicate_name: "errors.duplicateName",
  invalid_ref: "errors.invalidRef",
  cycle_detected: "errors.cycleDetected",
  max_depth: "errors.maxDepth",
  cannot_nest_user: "errors.cannotNestUser",
  name_contains_comma: "errors.nameContainsComma",
  referenced_by: "errors.referencedBy",
};

export type ModelRoutingApiMode = "admin" | "user";

export type ModelRoutingOwner =
  | { kind: "scope" }
  | { kind: "token"; tokenId: number };

type ModelRoutingListParams = PaginatedParams & {
  q?: string;
  scope?: "global" | "user" | "token";
  user_id?: number;
  token_id?: number;
};

type ModelRoutingMutationTarget = {
  id: number;
  owner?: ModelRoutingOwner;
};

const scopeOwner: ModelRoutingOwner = { kind: "scope" };

function routingBase(apiMode: ModelRoutingApiMode, owner: ModelRoutingOwner): string {
  if (owner.kind === "token") {
    const prefix = apiMode === "admin" ? "/admin" : "";
    return `${prefix}/tokens/${owner.tokenId}/model-routings`;
  }
  return apiMode === "admin" ? "/admin/model-routings" : "/model-routings";
}

function ownerQueryKey(owner: ModelRoutingOwner): readonly [string, number] {
  return [owner.kind, owner.kind === "token" ? owner.tokenId : 0];
}

function routingBody<T extends Record<string, unknown>>(
  body: T,
  owner: ModelRoutingOwner,
): T | Omit<T, "scope" | "user_id" | "token_id"> {
  if (owner.kind !== "token") return body;
  const tokenBody: Record<string, unknown> = { ...body };
  delete tokenBody.scope;
  delete tokenBody.user_id;
  delete tokenBody.token_id;
  return tokenBody as Omit<T, "scope" | "user_id" | "token_id">;
}

export function useModelRoutings(
  params: ModelRoutingListParams = {},
  apiMode: ModelRoutingApiMode = "admin",
  owner: ModelRoutingOwner = scopeOwner,
) {
  return useQuery({
    queryKey: ["model-routings", apiMode, ...ownerQueryKey(owner), params],
    queryFn: () =>
      api.get<PaginatedResponse<ModelRouting>>(
        `${routingBase(apiMode, owner)}${buildQuery(params)}`
      ),
  });
}

export function useModelRouting(
  id: number | null,
  apiMode: ModelRoutingApiMode = "admin",
  owner: ModelRoutingOwner = scopeOwner,
) {
  return useQuery({
    queryKey: ["model-routing", apiMode, ...ownerQueryKey(owner), id],
    queryFn: () => api.get<ModelRouting>(`${routingBase(apiMode, owner)}/${id}`),
    enabled: id !== null && id > 0,
  });
}

export function useCreateModelRouting(
  apiMode: ModelRoutingApiMode = "admin",
  owner: ModelRoutingOwner = scopeOwner,
) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (body: {
      name: string;
      scope: 'global' | 'user' | 'token';
      user_id?: number;
      token_id?: number;
      members: RoutingMember[];
      enabled?: boolean;
      remark?: string;
    }) => api.post<ModelRouting>(routingBase(apiMode, owner), routingBody(body, owner)),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["model-routings"] });
    },
  });
}

export function useUpdateModelRouting(
  apiMode: ModelRoutingApiMode = "admin",
  owner: ModelRoutingOwner = scopeOwner,
) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ id, owner: ownerOverride, ...body }: ModelRoutingMutationTarget & Partial<ModelRouting>) => {
      const effectiveOwner = ownerOverride ?? owner;
      return api.put<ModelRouting>(
        `${routingBase(apiMode, effectiveOwner)}/${id}`,
        routingBody(body, effectiveOwner),
      );
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["model-routings"] });
    },
  });
}

export function useDeleteModelRouting(
  apiMode: ModelRoutingApiMode = "admin",
  owner: ModelRoutingOwner = scopeOwner,
) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (target: number | ModelRoutingMutationTarget) => {
      const id = typeof target === "number" ? target : target.id;
      const effectiveOwner = typeof target === "number" ? owner : target.owner ?? owner;
      return api.delete<void>(`${routingBase(apiMode, effectiveOwner)}/${id}`);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["model-routings"] });
    },
  });
}

/**
 * admin 视图候选集。user portal 改用 useRoutingCandidatesByToken。
 */
export function useRoutingCandidates(opts?: { enabled?: boolean }) {
  return useQuery({
    queryKey: ["routing-candidates", "admin"],
    enabled: opts?.enabled ?? true,
    queryFn: () =>
      api.get<RoutingCandidates>("/admin/model-routings/candidates"),
  });
}

export function usePreviewModelRouting(
  apiMode: ModelRoutingApiMode = "admin",
  owner: ModelRoutingOwner = scopeOwner,
) {
  return useMutation({
    mutationFn: (body: {
      members: RoutingMember[];
      self_name?: string;
      self_scope?: 'global' | 'user' | 'token';
      self_user_id?: number;
    }) => api.post<RoutingPreview>(`${routingBase(apiMode, owner)}/preview`, body),
  });
}

/**
 * 获取所有 enabled global routing 名（user portal 视图，admin 应继续走 useRoutingCandidates("admin")）。
 */
export function useGlobalRoutingNames(enabled = true) {
  return useQuery({
    queryKey: ["global-routing-names"],
    staleTime: 30_000,
    enabled,
    queryFn: () =>
      api.get<RoutingNamesResp>("/model-routings/global-routing-names"),
  });
}

/**
 * 用所选令牌获取真实模型候选，另取所有启用的全局路由名。
 */
export function useRoutingCandidatesByToken(
  tokenKey: string | null | undefined,
) {
  const routingNamesQuery = useGlobalRoutingNames(!!tokenKey);

  return useQuery({
    queryKey: ["routing-candidates-by-token", tokenKey],
    enabled: !!tokenKey && routingNamesQuery.isSuccess,
    staleTime: 30_000,
    queryFn: async () => {
      if (!tokenKey) {
        return { models: [], global_routings: [] };
      }
      // 1. 以所选令牌读取模型候选，不使用会写入会话 JWT 的 ApiClient。
      const candidatesPath = "/v1/routing-member-candidates";
      const res = await fetch(candidatesPath, {
        headers: {
          Authorization: `Bearer ${tokenKey}`,
        },
      });
      if (!res.ok) {
        throw new Error(`${candidatesPath} ${res.status}`);
      }
      const candidates = (await res.json()) as Pick<RoutingCandidates, "models" | "visible_refs">;
      // 2. 把真实模型和全局路由分别列入候选。
      return {
        ...candidates,
        global_routings: routingNamesQuery.data?.names ?? [],
      };
    },
  });
}

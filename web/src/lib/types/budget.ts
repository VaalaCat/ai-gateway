export type QuotaMetric = "raw_cost" | "billed_cost" | "tokens" | "calls";
export type PeriodKind = "lifetime" | "interval" | "daily" | "weekly" | "monthly";
export type QuotaOwnerType = "user" | "group" | "token" | "channel" | "funding_source";
export type GrantMethod = "purchase" | "grant";

export interface QuotaPeriod {
  kind: PeriodKind;
  anchor?: string;
  timezone?: string;
  duration_seconds?: number;
}
export interface QuotaSpec {
  metric: QuotaMetric;
  limit: number;
  period: QuotaPeriod;
}
export interface BillingPlanInput {
  name: string;
  description: string;
  price: number;
  duration_days: number;
  priority: number;
  purchasable: boolean;
  quotas: QuotaSpec[];
}
export interface BillingPlan extends BillingPlanInput {
  id: number;
}
export interface FundingSource {
  id: number;
  user_id: number;
  plan_id: number;
  name: string;
  is_wallet: boolean;
  priority: number;
  paid_amount: number;
  grant_method: GrantMethod;
  operation_id: string;
  starts_at: number;
  expires_at: number;
}
export interface AccountQuota extends QuotaSpec {
  id: number;
  used: number;
  period_start: number;
  reset_at: number;
}
export interface BillingAccount {
  quota: number;
  used_quota: number;
  wallet_funding_source_id?: number;
  subscriptions: (Pick<FundingSource, "id" | "name" | "starts_at" | "expires_at" | "grant_method"> & {
    quotas: AccountQuota[];
  })[];
  history: FundingSource[];
  history_total: number;
}
export type FundingSourceOption = Pick<FundingSource, "id" | "name" | "plan_id" | "is_wallet">;

export interface LogFundingSource {
  funding_source_id?: number;
  funding_source_name?: string;
  plan_id?: number;
  free?: boolean;
}
export interface QuotaRecord {
  id: number;
  owner_type: QuotaOwnerType;
  owner_id: number;
  metric: QuotaMetric;
  limit: number;
  period_kind: PeriodKind;
  period_anchor: number;
  period_timezone: string;
  period_duration_seconds: number;
  starts_at: number;
  expires_at: number;
  ended?: boolean;
}
export interface QuotaUsage {
  quota_id: number;
  period_start: number;
  used: number;
}
export interface PurchaseInput {
  planId: number;
  operation_id: string;
  expected_price: number;
}

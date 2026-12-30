import { useTranslations } from "next-intl";
import { useAdminPlans, useFundingSourceOptions } from "@/lib/api/budget";
import type { BillingPlan, FundingSourceOption } from "@/lib/types/budget";
import type { EntityAdapter } from "../types";

function label(option: { id: number; name: string }) {
  return option.name ? `${option.name} #${option.id}` : `#${option.id}`;
}

function matches(option: { id: number; name: string }, search = "") {
  return label(option).toLowerCase().includes(search.trim().toLowerCase());
}

export const fundingSourceAdapter: EntityAdapter<FundingSourceOption> = {
  name: "funding-source",
  useList: ({ ownerUserId, enabled, search }) => {
    const t = useTranslations("budget");
    const query = useFundingSourceOptions(ownerUserId, enabled);
    const rows = query.data?.map((row) => row.is_wallet ? { ...row, name: t("wallet") } : row);
    return { ...query, data: rows && { data: rows.filter((row) => matches(row, search)) } };
  },
  useOne: (id, opts) => {
    const t = useTranslations("budget");
    const query = useFundingSourceOptions(opts?.ownerUserId, Boolean(id));
    const row = query.data?.find((source) => String(source.id) === id);
    return { ...query, data: row?.is_wallet ? { ...row, name: t("wallet") } : row };
  },
  getLabel: label,
  getValue: (item) => String(item.id),
  labelForValue: (value) => value ? `#${value}` : undefined,
};

export const billingPlanAdapter: EntityAdapter<BillingPlan> = {
  name: "billing-plan",
  useList: ({ enabled, search }) => {
    const query = useAdminPlans(enabled);
    return { ...query, data: query.data && { data: query.data.filter((row) => matches(row, search)) } };
  },
  useOne: (id) => {
    const query = useAdminPlans(Boolean(id));
    return { ...query, data: query.data?.find((plan) => String(plan.id) === id) };
  },
  getLabel: label,
  getValue: (item) => String(item.id),
  labelForValue: (value) => value ? `#${value}` : undefined,
};
